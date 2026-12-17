package nas

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"godsend/services/library"
	"godsend/services/metadata"
)

// Phase 5A HTTP surface: logical game grouping, metadata corrections,
// locally cached artwork and optional provider settings. Every route sits
// behind the authenticated mux (session + CSRF on POST). External providers
// are disabled by default and only contacted on explicit refresh/test.

type groupDTO struct {
	Key                 string       `json:"key"`
	TitleID             string       `json:"titleId"`
	Name                string       `json:"name"`
	OriginalName        string       `json:"originalName"`
	CanonicalTitle      string       `json:"canonicalTitle,omitempty"`
	UserTitle           string       `json:"userTitle,omitempty"`
	Edition             string       `json:"edition,omitempty"`
	Region              string       `json:"region,omitempty"`
	Publisher           string       `json:"publisher,omitempty"`
	Ambiguous           bool         `json:"ambiguous"`
	Ambiguity           []string     `json:"ambiguity"`
	DiscCount           int          `json:"discCount"`
	TotalDiscs          int          `json:"totalDiscs"`
	MissingDiscs        []int        `json:"missingDiscs"`
	Incomplete          bool         `json:"incomplete"`
	Size                int64        `json:"size"`
	Formats             []string     `json:"formats"`
	Kinds               []string     `json:"kinds"`
	DLCCount            int          `json:"dlcCount"`
	TitleUpdateCount    int          `json:"titleUpdateCount"`
	RelatedCount        int          `json:"relatedCount"`
	RelatedShared       bool         `json:"relatedShared"`
	CoverArtworkID      int64        `json:"coverArtworkId,omitempty"`
	BackgroundArtworkID int64        `json:"backgroundArtworkId,omitempty"`
	BannerArtworkID     int64        `json:"bannerArtworkId,omitempty"`
	IconArtworkID       int64        `json:"iconArtworkId,omitempty"`
	Discs               []packageDTO `json:"discs"`
}

type artworkDTO struct {
	ID          int64  `json:"id"`
	Kind        string `json:"kind"`
	Provider    string `json:"provider"`
	ContentType string `json:"contentType"`
	Size        int64  `json:"size"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	Selected    bool   `json:"selected"`
	URL         string `json:"url"`
}

func projectArtwork(items []library.Artwork) []artworkDTO {
	out := make([]artworkDTO, len(items))
	for i, a := range items {
		out[i] = artworkDTO{
			ID: a.ID, Kind: a.Kind, Provider: a.Provider, ContentType: a.ContentType,
			Size: a.Size, Width: a.Width, Height: a.Height, Selected: a.Selected,
			URL: fmt.Sprintf("/api/v1/library/artwork/%d", a.ID),
		}
	}
	return out
}

func projectGroups(pr projector, groups []library.Group) []groupDTO {
	out := make([]groupDTO, len(groups))
	for i, g := range groups {
		out[i] = groupDTO{
			Key: g.Key, TitleID: g.TitleID, Name: displayText(g.Name),
			OriginalName:   displayText(g.OriginalName),
			CanonicalTitle: displayText(g.CanonicalTitle), UserTitle: displayText(g.UserTitle),
			Edition: g.Edition, Region: g.Region, Publisher: displayText(g.Publisher),
			Ambiguous: g.Ambiguous, Ambiguity: append([]string{}, g.Ambiguity...),
			DiscCount: g.DiscCount, TotalDiscs: g.TotalDiscs,
			MissingDiscs: append([]int{}, g.MissingDiscs...), Incomplete: g.Incomplete,
			Size: g.Size, Formats: append([]string{}, g.Formats...),
			Kinds: append([]string{}, g.Kinds...), DLCCount: g.DLCCount,
			TitleUpdateCount: g.TitleUpdateCount, RelatedCount: g.RelatedCount,
			RelatedShared: g.RelatedShared, CoverArtworkID: g.CoverArtworkID,
			BackgroundArtworkID: g.BackgroundArtworkID, BannerArtworkID: g.BannerArtworkID,
			IconArtworkID: g.IconArtworkID, Discs: pr.projectAll(g.Discs, false),
		}
		if out[i].Ambiguity == nil {
			out[i].Ambiguity = []string{}
		}
		if out[i].MissingDiscs == nil {
			out[i].MissingDiscs = []int{}
		}
		if out[i].Formats == nil {
			out[i].Formats = []string{}
		}
		if out[i].Kinds == nil {
			out[i].Kinds = []string{}
		}
	}
	return out
}

func decodeLarge(w http.ResponseWriter, r *http.Request, value any, limit int64) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(value); err != nil || dec.Decode(new(any)) != io.EOF {
		fail(w, 400, "invalid_request")
		return false
	}
	return true
}

// titleVisible ensures metadata/artwork operations only target titles that
// are actually in the visible catalog.
func titleVisible(ctx context.Context, idx *library.Index, titleID string) (library.Game, bool) {
	g, err := idx.BrowseGame(ctx, titleID)
	return g, err == nil
}

func validTitleParam(w http.ResponseWriter, raw string) (string, bool) {
	if !hexTitle.MatchString(raw) || strings.EqualFold(raw, "00000000") || strings.EqualFold(raw, "FFFFFFFF") {
		fail(w, 400, "invalid_title")
		return "", false
	}
	return strings.ToUpper(raw), true
}

var knownProviders = []string{"xboxunity", "romm", "xbox-cdn"}

// Shared provider instances so health/backoff state (notably the legacy
// Xbox CDN failure backoff) survives across requests instead of resetting
// on every refresh. RomM instances are keyed by their non-secret config;
// the secret is refreshed in place when it changes.
var providerCache = struct {
	sync.Mutex
	byKey map[string]metadata.Provider
}{byKey: map[string]metadata.Provider{}}

func buildProvider(cfg library.ProviderConfig) (metadata.Provider, error) {
	key := cfg.Name
	if cfg.Name == "romm" {
		key = fmt.Sprintf("romm|%s|%s|%t", cfg.BaseURL, cfg.Username, cfg.AllowExternalArtwork)
	}
	if cfg.Name == "xbox-cdn" {
		// The legacy-HTTP opt-in is part of the instance identity so
		// toggling it takes effect immediately.
		key = fmt.Sprintf("xbox-cdn|%t", cfg.AllowLegacyHTTPArtwork)
	}
	providerCache.Lock()
	defer providerCache.Unlock()
	if existing, ok := providerCache.byKey[key]; ok {
		if romm, isRomM := existing.(*metadata.RomM); isRomM {
			romm.Secret = cfg.Secret
		}
		return existing, nil
	}
	var provider metadata.Provider
	switch cfg.Name {
	case "xboxunity":
		provider = &metadata.XboxUnity{}
	case "xbox-cdn":
		provider = &metadata.XboxCDN{AllowLegacyHTTPArtwork: cfg.AllowLegacyHTTPArtwork}
	case "romm":
		provider = &metadata.RomM{BaseURL: cfg.BaseURL, Username: cfg.Username, Secret: cfg.Secret,
			AllowExternalArtwork: cfg.AllowExternalArtwork}
	default:
		return nil, errors.New("unknown provider")
	}
	providerCache.byKey[key] = provider
	return provider, nil
}

type providerHealthDTO struct {
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
	Legacy bool   `json:"legacy,omitempty"`
}

func providerHealth(cfg library.ProviderConfig) *providerHealthDTO {
	provider, err := buildProvider(cfg)
	if err != nil {
		return nil
	}
	reporter, ok := provider.(metadata.HealthReporter)
	if !ok {
		return nil
	}
	h := reporter.Health()
	return &providerHealthDTO{Status: string(h.Status), Detail: h.Detail, Legacy: h.Legacy}
}

func providerErrorCode(err error) string {
	// Prefer the provider package's own sanitized kind when it has one.
	// KindDisabled covers both a disabled provider and the Xbox CDN
	// legacy-HTTP artwork opt-in being off (the refresh result also
	// carries the legacy_http_artwork_disabled warning in that case).
	switch kind := string(metadata.KindOf(err)); kind {
	case "not_found", "provider_unavailable", "malformed_response",
		"untrusted_destination", "provider_disabled", "auth_failed",
		"unsupported_media":
		return kind
	}
	switch {
	case errors.Is(err, metadata.ErrNotFound):
		return "not_found"
	case errors.Is(err, metadata.ErrUntrusted):
		return "untrusted_destination"
	case errors.Is(err, metadata.ErrMalformed):
		return "malformed_response"
	case errors.Is(err, metadata.ErrDisabled):
		return "provider_disabled"
	default:
		return "provider_unavailable"
	}
}

type refreshResultDTO struct {
	Provider       string   `json:"provider"`
	OK             bool     `json:"ok"`
	Partial        bool     `json:"partial,omitempty"`
	Warnings       []string `json:"warnings,omitempty"`
	ArtworkErrors  []string `json:"artworkErrors,omitempty"`
	Error          string   `json:"error,omitempty"`
	ArtworkStored  int      `json:"artworkStored"`
	CanonicalTitle string   `json:"canonicalTitle,omitempty"`
}

// refreshTitle runs enabled providers (or one named provider) for a title,
// storing canonical metadata and validated artwork in the local cache.
// Individual provider failures are reported, never fatal to the others.
func refreshTitle(ctx context.Context, idx *library.Index, titleID, only string) ([]refreshResultDTO, error) {
	game, err := idx.BrowseGame(ctx, titleID)
	if err != nil {
		return nil, err
	}
	name := ""
	if len(game.Bases) > 0 {
		name = library.CleanDisplayName(game.Bases[0].Name)
	} else if len(game.Related) > 0 {
		name = library.CleanDisplayName(game.Related[0].Name)
	}
	configs, err := idx.ProviderConfigs(ctx)
	if err != nil {
		return nil, err
	}
	byName := map[string]library.ProviderConfig{}
	for _, c := range configs {
		byName[c.Name] = c
	}
	// Manual refresh follows the same persisted provider priority as batch.
	order := knownProviders
	if settings, err := idx.BatchSettings(ctx); err == nil {
		order = effectivePriority(settings.ProviderPriority)
	}
	results := []refreshResultDTO{}
	for _, providerName := range order {
		if only != "" && only != providerName {
			continue
		}
		cfg := byName[providerName]
		cfg.Name = providerName
		if !cfg.Enabled {
			if only != "" {
				results = append(results, refreshResultDTO{Provider: providerName, Error: "provider_disabled"})
			}
			continue
		}
		provider, err := buildProvider(cfg)
		if err != nil {
			results = append(results, refreshResultDTO{Provider: providerName, Error: "provider_unavailable"})
			continue
		}
		res := refreshResultDTO{Provider: providerName}
		found, err := provider.Lookup(ctx, metadata.Query{TitleID: titleID, Name: name})
		if err != nil {
			res.Error = providerErrorCode(err)
			results = append(results, res)
			continue
		}
		res.Partial = found.Partial
		res.Warnings = found.Warnings
		res.CanonicalTitle = displayText(found.CanonicalTitle)
		if found.CanonicalTitle != "" || found.Description != "" || found.Publisher != "" {
			_, _ = idx.SetProviderMetadata(ctx, library.TitleMetadata{
				TitleID: titleID, CanonicalTitle: found.CanonicalTitle,
				Description: found.Description, Publisher: found.Publisher,
				Developer: found.Developer, ReleaseDate: found.ReleaseDate,
				Region: found.Region, Edition: found.Edition,
				Provider: providerName, ProviderRef: found.ProviderRef,
			})
		}
		perKind := map[string]int{}
		for _, cand := range found.Artwork {
			if perKind[cand.Kind] >= 4 {
				continue
			}
			data, err := provider.FetchArtwork(ctx, cand)
			if err != nil {
				// Never swallow artwork failures silently: a metadata-only
				// outcome must be visible as partial, with the reason kind.
				res.ArtworkErrors = append(res.ArtworkErrors, providerErrorCode(err))
				continue
			}
			if _, err := idx.StoreArtwork(ctx, titleID, cand.Kind, providerName, cand.ProviderRef, data); err != nil {
				res.ArtworkErrors = append(res.ArtworkErrors, "invalid_artwork")
				continue
			}
			perKind[cand.Kind]++
			res.ArtworkStored++
		}
		if len(found.Artwork) > 0 && res.ArtworkStored == 0 {
			res.Partial = true
		}
		res.OK = !res.Partial
		results = append(results, res)
	}
	return results, nil
}

func registerLibraryTools(mux *http.ServeMux, idx *library.Index) {
	const base = "/api/v1/library"

	// Grouped games list (Games presentation mode).
	mux.HandleFunc("GET "+base+"/games", func(w http.ResponseWriter, r *http.Request) {
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			fail(w, 400, "invalid_filter")
			return
		}
		f := library.GroupFilter{Sort: "name"}
		for key, values := range q {
			if len(values) != 1 || len(values[0]) > 512 {
				fail(w, 400, "invalid_filter")
				return
			}
			v := values[0]
			switch key {
			case "search":
				f.Search = strings.TrimSpace(v)
			case "collection", "kind":
				// Packages-mode collection (all/GOD/ISO/XEX/XBLA); "kind"
				// is accepted as an alias because Packages mode names the
				// same selection that way. Both must agree when present.
				collection, ok := library.NormalizeCollection(v)
				if !ok || (f.Collection != "" && f.Collection != collection) {
					fail(w, 400, "invalid_filter")
					return
				}
				f.Collection = collection
			case "sort":
				switch v {
				case "", "name", "size", "discs":
					f.Sort = v
				default:
					fail(w, 400, "invalid_filter")
					return
				}
			case "desc":
				if v != "true" && v != "false" {
					fail(w, 400, "invalid_filter")
					return
				}
				f.Desc = v == "true"
			case "limit", "offset":
				n, err := strconv.ParseUint(v, 10, 31)
				if err != nil || (key == "limit" && (n == 0 || n > 500)) {
					fail(w, 400, "invalid_filter")
					return
				}
				if key == "limit" {
					f.Limit = int(n)
				} else {
					f.Offset = int(n)
				}
			default:
				fail(w, 400, "invalid_filter")
				return
			}
		}
		page, err := idx.BrowseGroups(r.Context(), f)
		if err != nil {
			catalogError(w, err)
			return
		}
		pr, err := loadProjector(r.Context(), idx)
		if err != nil {
			catalogError(w, err)
			return
		}
		respond(w, 200, struct {
			Items []groupDTO `json:"items"`
			Total int        `json:"total"`
		}{projectGroups(pr, page.Groups), page.Total})
	})

	// Locally cached artwork bytes (authenticated; never proxied live).
	mux.HandleFunc("GET "+base+"/artwork/{id}", func(w http.ResponseWriter, r *http.Request) {
		n, err := strconv.ParseUint(r.PathValue("id"), 10, 63)
		if err != nil || n == 0 {
			fail(w, 400, "invalid_id")
			return
		}
		art, data, err := idx.ArtworkData(r.Context(), int64(n))
		if errors.Is(err, sql.ErrNoRows) {
			fail(w, 404, "not_found")
			return
		}
		if err != nil {
			fail(w, 500, "catalog_unavailable")
			return
		}
		// Artwork only serves for titles still in the visible catalog.
		if _, ok := titleVisible(r.Context(), idx, art.TitleID); !ok {
			fail(w, 404, "not_found")
			return
		}
		w.Header().Set("Content-Type", art.ContentType)
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Header().Set("Content-Disposition", "inline")
		w.WriteHeader(200)
		if r.Method != http.MethodHead {
			_, _ = w.Write(data)
		}
	})

	// Display-name corrections (overlay only; source metadata untouched).
	mux.HandleFunc("POST "+base+"/titles/{titleId}/metadata", func(w http.ResponseWriter, r *http.Request) {
		titleID, ok := validTitleParam(w, r.PathValue("titleId"))
		if !ok {
			return
		}
		var body struct {
			UserTitle *string `json:"userTitle"`
		}
		if !decode(w, r, &body) {
			return
		}
		if body.UserTitle == nil {
			fail(w, 400, "invalid_request")
			return
		}
		if _, ok := titleVisible(r.Context(), idx, titleID); !ok {
			fail(w, 404, "not_found")
			return
		}
		meta, err := idx.SetUserTitle(r.Context(), titleID, *body.UserTitle)
		if err != nil {
			fail(w, 400, "invalid_request")
			return
		}
		respond(w, 200, map[string]any{
			"titleId": titleID, "userTitle": meta.UserTitle,
			"canonicalTitle": meta.CanonicalTitle, "metadataProvider": meta.Provider,
		})
	})
	mux.HandleFunc("POST "+base+"/packages/{id}/metadata", func(w http.ResponseWriter, r *http.Request) {
		n, err := strconv.ParseUint(r.PathValue("id"), 10, 63)
		if err != nil || n == 0 {
			fail(w, 400, "invalid_id")
			return
		}
		var body struct {
			UserTitle *string `json:"userTitle"`
		}
		if !decode(w, r, &body) {
			return
		}
		if body.UserTitle == nil {
			fail(w, 400, "invalid_request")
			return
		}
		if _, _, err := idx.BrowsePackage(r.Context(), int64(n)); err != nil {
			fail(w, 404, "not_found")
			return
		}
		if err := idx.SetPackageUserTitle(r.Context(), int64(n), *body.UserTitle); err != nil {
			fail(w, 400, "invalid_request")
			return
		}
		respond(w, 200, map[string]any{"packageId": n, "userTitle": strings.TrimSpace(*body.UserTitle)})
	})

	// Manual artwork refresh from enabled providers.
	mux.HandleFunc("POST "+base+"/titles/{titleId}/artwork/refresh", func(w http.ResponseWriter, r *http.Request) {
		titleID, ok := validTitleParam(w, r.PathValue("titleId"))
		if !ok {
			return
		}
		var body struct {
			Provider string `json:"provider"`
		}
		if !decode(w, r, &body) {
			return
		}
		if body.Provider != "" {
			known := false
			for _, name := range knownProviders {
				known = known || name == body.Provider
			}
			if !known {
				fail(w, 400, "invalid_provider")
				return
			}
		}
		if _, ok := titleVisible(r.Context(), idx, titleID); !ok {
			fail(w, 404, "not_found")
			return
		}
		results, err := refreshTitle(r.Context(), idx, titleID, body.Provider)
		if err != nil {
			catalogError(w, err)
			return
		}
		if len(results) == 0 {
			fail(w, 409, "provider_disabled")
			return
		}
		artwork, _ := idx.ListArtwork(r.Context(), titleID)
		respond(w, 200, map[string]any{"results": results, "artwork": projectArtwork(artwork)})
	})

	mux.HandleFunc("POST "+base+"/titles/{titleId}/artwork/select", func(w http.ResponseWriter, r *http.Request) {
		titleID, ok := validTitleParam(w, r.PathValue("titleId"))
		if !ok {
			return
		}
		var body struct {
			ArtworkID int64 `json:"artworkId"`
		}
		if !decode(w, r, &body) {
			return
		}
		if body.ArtworkID <= 0 {
			fail(w, 400, "invalid_request")
			return
		}
		if err := idx.SelectArtwork(r.Context(), titleID, body.ArtworkID); err != nil {
			fail(w, 404, "not_found")
			return
		}
		artwork, _ := idx.ListArtwork(r.Context(), titleID)
		respond(w, 200, map[string]any{"artwork": projectArtwork(artwork)})
	})

	// Locally imported artwork (base64 JSON, validated and re-encoded).
	mux.HandleFunc("POST "+base+"/titles/{titleId}/artwork/import", func(w http.ResponseWriter, r *http.Request) {
		titleID, ok := validTitleParam(w, r.PathValue("titleId"))
		if !ok {
			return
		}
		var body struct {
			Kind       string `json:"kind"`
			DataBase64 string `json:"dataBase64"`
		}
		if !decodeLarge(w, r, &body, 12<<20) {
			return
		}
		if _, ok := titleVisible(r.Context(), idx, titleID); !ok {
			fail(w, 404, "not_found")
			return
		}
		data, err := base64.StdEncoding.DecodeString(body.DataBase64)
		if err != nil {
			fail(w, 400, "invalid_artwork")
			return
		}
		art, err := idx.StoreArtwork(r.Context(), titleID, body.Kind, "local", "", data)
		if err != nil {
			fail(w, 400, "invalid_artwork")
			return
		}
		// A manual import becomes the selection for its kind.
		_ = idx.SelectArtwork(r.Context(), titleID, art.ID)
		artwork, _ := idx.ListArtwork(r.Context(), titleID)
		respond(w, 200, map[string]any{"artwork": projectArtwork(artwork)})
	})

	mux.HandleFunc("POST "+base+"/titles/{titleId}/artwork/invalidate", func(w http.ResponseWriter, r *http.Request) {
		titleID, ok := validTitleParam(w, r.PathValue("titleId"))
		if !ok {
			return
		}
		var body struct {
			Kind string `json:"kind"`
		}
		if !decode(w, r, &body) {
			return
		}
		removed, err := idx.InvalidateArtwork(r.Context(), titleID, body.Kind)
		if err != nil {
			fail(w, 400, "invalid_request")
			return
		}
		respond(w, 200, map[string]any{"removed": removed})
	})

	registerProviders(mux, idx)
}

type providerDTO struct {
	Name                 string `json:"name"`
	Enabled              bool   `json:"enabled"`
	BaseURL              string `json:"baseUrl"`
	Username             string `json:"username"`
	HasSecret            bool   `json:"hasSecret"`
	AllowExternalArtwork bool   `json:"allowExternalArtwork"`
	// AllowLegacyHTTPArtwork is the Xbox CDN plain-HTTP artwork opt-in
	// (exact host download.xbox.com only; default off). Not a secret.
	AllowLegacyHTTPArtwork bool               `json:"allowLegacyHttpArtwork"`
	Health                 *providerHealthDTO `json:"health,omitempty"`
}

func toProviderDTO(c library.ProviderConfig) providerDTO {
	return providerDTO{Name: c.Name, Enabled: c.Enabled, BaseURL: c.BaseURL,
		Username: c.Username, HasSecret: c.Secret != "",
		AllowExternalArtwork:   c.AllowExternalArtwork,
		AllowLegacyHTTPArtwork: c.AllowLegacyHTTPArtwork, Health: providerHealth(c)}
}

func registerProviders(mux *http.ServeMux, idx *library.Index) {
	const base = "/api/v1/providers"
	mux.HandleFunc("GET "+base, func(w http.ResponseWriter, r *http.Request) {
		configs, err := idx.ProviderConfigs(r.Context())
		if err != nil {
			catalogError(w, err)
			return
		}
		byName := map[string]library.ProviderConfig{}
		for _, c := range configs {
			byName[c.Name] = c
		}
		out := make([]providerDTO, 0, len(knownProviders))
		for _, name := range knownProviders {
			c := byName[name]
			// Secret is never serialized; only whether one is stored.
			c.Name = name
			out = append(out, toProviderDTO(c))
		}
		used, entries, _ := idx.ArtworkCacheStats(r.Context())
		limit, _ := idx.ArtworkCacheLimit(r.Context())
		respond(w, 200, map[string]any{
			"providers": out,
			"cache":     map[string]any{"bytesUsed": used, "entries": entries, "limitBytes": limit},
		})
	})
	mux.HandleFunc("POST "+base+"/cache", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			LimitMB int64 `json:"limitMb"`
		}
		if !decode(w, r, &body) {
			return
		}
		if body.LimitMB <= 0 {
			fail(w, 400, "invalid_request")
			return
		}
		if err := idx.SetArtworkCacheLimit(r.Context(), body.LimitMB<<20); err != nil {
			fail(w, 400, "invalid_request")
			return
		}
		respond(w, 200, map[string]any{"limitBytes": body.LimitMB << 20})
	})
	mux.HandleFunc("POST "+base+"/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		known := false
		for _, candidate := range knownProviders {
			known = known || candidate == name
		}
		if !known {
			fail(w, 404, "not_found")
			return
		}
		var body struct {
			Enabled                bool   `json:"enabled"`
			BaseURL                string `json:"baseUrl"`
			Username               string `json:"username"`
			Secret                 string `json:"secret"`
			ClearSecret            bool   `json:"clearSecret"`
			AllowExternalArtwork   bool   `json:"allowExternalArtwork"`
			AllowLegacyHTTPArtwork bool   `json:"allowLegacyHttpArtwork"`
		}
		if !decode(w, r, &body) {
			return
		}
		body.BaseURL = strings.TrimSpace(body.BaseURL)
		body.Username = strings.TrimSpace(body.Username)
		if name == "romm" {
			if body.Enabled && body.BaseURL == "" {
				fail(w, 400, "invalid_provider_config")
				return
			}
			if body.BaseURL != "" {
				u, err := url.Parse(body.BaseURL)
				if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" ||
					u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
					fail(w, 400, "invalid_provider_config")
					return
				}
			}
		} else if body.BaseURL != "" {
			// Fixed-host providers cannot be pointed elsewhere.
			fail(w, 400, "invalid_provider_config")
			return
		}
		existing, _, err := idx.ProviderConfig(r.Context(), name)
		if err != nil {
			catalogError(w, err)
			return
		}
		secret := existing.Secret
		if body.ClearSecret {
			secret = ""
		} else if body.Secret != "" {
			secret = body.Secret
		}
		cfg := library.ProviderConfig{
			Name: name, Enabled: body.Enabled, BaseURL: body.BaseURL,
			Username: body.Username, Secret: secret,
			AllowExternalArtwork:   body.AllowExternalArtwork && name == "romm",
			AllowLegacyHTTPArtwork: body.AllowLegacyHTTPArtwork && name == "xbox-cdn",
		}
		if err := idx.SetProviderConfig(r.Context(), cfg); err != nil {
			fail(w, 400, "invalid_provider_config")
			return
		}
		respond(w, 200, toProviderDTO(cfg))
	})
	mux.HandleFunc("POST "+base+"/{name}/test", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		var body struct{}
		if !decode(w, r, &body) {
			return
		}
		cfg, _, err := idx.ProviderConfig(r.Context(), name)
		if err != nil {
			catalogError(w, err)
			return
		}
		cfg.Name = name
		provider, err := buildProvider(cfg)
		if err != nil {
			fail(w, 404, "not_found")
			return
		}
		if !cfg.Enabled {
			fail(w, 409, "provider_disabled")
			return
		}
		if err := provider.Test(r.Context()); err != nil {
			respond(w, 200, map[string]any{"ok": false, "error": providerErrorCode(err)})
			return
		}
		respond(w, 200, map[string]any{"ok": true})
	})
}
