package metadata

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	maxJSONBytes  = 2 << 20
	maxImageBytes = 8 << 20
)

func jsonHeaders() http.Header {
	h := http.Header{}
	h.Set("Accept", "application/json")
	return h
}

func imageHeaders() http.Header {
	h := http.Header{}
	h.Set("Accept", "image/jpeg,image/png")
	return h
}

// ---- XboxUnity -----------------------------------------------------------
// Reuses the interfaces the original GODsend already relies on
// (services/title_lookup.go TitleList search and electron coverArtService
// /api/Covers), upgraded to HTTPS and restricted to xboxunity.net hosts.
// Cover rows pointing at third-party hosts are dropped rather than fetched.

type XboxUnity struct {
	BaseURL string // test seam; empty means https://xboxunity.net
	Fetcher *Fetcher
}

func (p *XboxUnity) Name() string { return "xboxunity" }

func (p *XboxUnity) base() string {
	if p.BaseURL != "" {
		return strings.TrimSuffix(p.BaseURL, "/")
	}
	return "https://xboxunity.net"
}

func (p *XboxUnity) fetcher() *Fetcher {
	if p.Fetcher != nil {
		return p.Fetcher
	}
	return &Fetcher{AllowedHosts: []string{"xboxunity.net", "*.xboxunity.net"}}
}

func (p *XboxUnity) Test(ctx context.Context) error {
	_, _, err := p.fetcher().Fetch(ctx, p.base()+"/api/Covers/00000000", jsonHeaders(), maxJSONBytes)
	if err == ErrNotFound {
		return nil
	}
	return err
}

func (p *XboxUnity) Lookup(ctx context.Context, q Query) (Result, error) {
	if !validTitleID(q.TitleID) {
		return Result{}, ErrNotFound
	}
	titleID := strings.ToUpper(q.TitleID)
	var result Result
	result.ProviderRef = titleID
	// Canonical title from TitleList.
	body, _, err := p.fetcher().Fetch(ctx,
		p.base()+"/Resources/Lib/TitleList.php?search="+url.QueryEscape(titleID), jsonHeaders(), maxJSONBytes)
	if err != nil && err != ErrNotFound {
		return Result{}, err
	}
	if err == nil {
		var list struct {
			Items []struct {
				Name    string `json:"Name"`
				TitleID string `json:"TitleID"`
			} `json:"Items"`
		}
		if json.Unmarshal(body, &list) != nil {
			return Result{}, ErrMalformed
		}
		for _, item := range list.Items {
			if item.TitleID == "" || strings.EqualFold(item.TitleID, titleID) {
				result.CanonicalTitle = strings.TrimSpace(item.Name)
				break
			}
		}
	}
	// Covers.
	body, _, err = p.fetcher().Fetch(ctx, p.base()+"/api/Covers/"+titleID, jsonHeaders(), maxJSONBytes)
	if err != nil && err != ErrNotFound {
		return Result{}, err
	}
	if err == nil {
		var rows []struct {
			TitleID    string  `json:"titleid"`
			TitleIDAlt string  `json:"TitleID"`
			Front      string  `json:"front"`
			Thumbnail  string  `json:"thumbnail"`
			URL        string  `json:"url"`
			Official   bool    `json:"official"`
			Rating     float64 `json:"rating"`
		}
		if json.Unmarshal(body, &rows) != nil {
			return Result{}, ErrMalformed
		}
		sort.SliceStable(rows, func(a, b int) bool {
			if rows[a].Official != rows[b].Official {
				return rows[a].Official
			}
			return rows[a].Rating > rows[b].Rating
		})
		seen := map[string]bool{}
		for _, row := range rows {
			rowTitle := row.TitleID
			if rowTitle == "" {
				rowTitle = row.TitleIDAlt
			}
			if rowTitle != "" && !strings.EqualFold(rowTitle, titleID) {
				continue // never attach another title's artwork
			}
			for _, cand := range []ArtworkCandidate{
				{Kind: "cover", URL: firstNonEmpty(row.Front, row.URL), ProviderRef: titleID},
				{Kind: "icon", URL: row.Thumbnail, ProviderRef: titleID},
			} {
				if cand.URL == "" || seen[cand.Kind+"\x00"+cand.URL] {
					continue
				}
				if !p.fetcher().hostAllowed(hostOf(cand.URL)) {
					continue
				}
				seen[cand.Kind+"\x00"+cand.URL] = true
				result.Artwork = append(result.Artwork, cand)
			}
			if len(result.Artwork) >= 8 {
				break
			}
		}
	}
	if result.CanonicalTitle == "" && len(result.Artwork) == 0 {
		return Result{}, ErrNotFound
	}
	return result, nil
}

func (p *XboxUnity) FetchArtwork(ctx context.Context, c ArtworkCandidate) ([]byte, error) {
	body, _, err := p.fetcher().Fetch(ctx, c.URL, imageHeaders(), maxImageBytes)
	return body, err
}

// ---- Xbox CDN ------------------------------------------------------------
// Reuses the catalog endpoints from the original coverArtService: CoverArt
// by Title ID plus the Catalog.asmx FindGames query whose live:image
// relationship types identify icon/background/banner assets. Only
// *.xboxlive.com / *.xbox.com destinations are fetched.

type XboxCDN struct {
	Locale  string // default en-US
	BaseURL string // test seam for the catalog host
	Fetcher *Fetcher
}

func (p *XboxCDN) Name() string { return "xbox-cdn" }

func (p *XboxCDN) locale() string {
	if regexp.MustCompile(`^[a-z]{2}-[A-Z]{2}$`).MatchString(p.Locale) {
		return p.Locale
	}
	return "en-US"
}

func (p *XboxCDN) fetcher() *Fetcher {
	if p.Fetcher != nil {
		return p.Fetcher
	}
	return &Fetcher{AllowedHosts: []string{"*.xboxlive.com", "*.xbox.com"}}
}

func (p *XboxCDN) catalogBase() string {
	if p.BaseURL != "" {
		return strings.TrimSuffix(p.BaseURL, "/")
	}
	return "https://catalog.xboxlive.com"
}

func (p *XboxCDN) cdnBase() string {
	if p.BaseURL != "" {
		return strings.TrimSuffix(p.BaseURL, "/")
	}
	return "https://catalog-cdn.xboxlive.com"
}

func (p *XboxCDN) Test(ctx context.Context) error {
	_, err := p.Lookup(ctx, Query{TitleID: "00000001"})
	if err == ErrNotFound {
		return nil
	}
	return err
}

var (
	liveImageBlock = regexp.MustCompile(`(?is)<live:image[^>]*>(.*?)</live:image>`)
	liveFileURL    = regexp.MustCompile(`(?is)<live:fileUrl[^>]*>\s*(https?://[^\s<]+)\s*</live:fileUrl>`)
	liveRelType    = regexp.MustCompile(`(?is)<live:relationshipType[^>]*>\s*(\d+)\s*</live:relationshipType>`)
)

func (p *XboxCDN) Lookup(ctx context.Context, q Query) (Result, error) {
	if !validTitleID(q.TitleID) {
		return Result{}, ErrNotFound
	}
	titleID := strings.ToUpper(q.TitleID)
	result := Result{ProviderRef: titleID}
	result.Artwork = append(result.Artwork, ArtworkCandidate{
		Kind: "cover", ProviderRef: titleID,
		URL: fmt.Sprintf("%s/Catalog/Product/CoverArt/%s/%s/1", p.catalogBase(), titleID, p.locale()),
	})
	params := url.Values{}
	add := func(name, value string) {
		params.Add("Names", name)
		params.Add("Values", value)
	}
	params.Set("methodName", "FindGames")
	add("Locale", p.locale())
	add("LegalLocale", p.locale())
	add("Store", "1")
	add("PageSize", "100")
	add("PageNum", "1")
	add("DetailView", "5")
	add("OfferFilterLevel", "1")
	add("MediaIds", "66acd000-77fe-1000-9115-d802"+titleID)
	add("UserTypes", "2")
	for _, mediaType := range []string{"1", "21", "23", "37", "46"} {
		add("MediaTypes", mediaType)
	}
	body, _, err := p.fetcher().Fetch(ctx,
		p.cdnBase()+"/Catalog/Catalog.asmx/Query?"+params.Encode(), imageHeaders(), maxJSONBytes)
	if err != nil && err != ErrNotFound {
		return Result{}, err
	}
	if err == nil {
		for _, block := range liveImageBlock.FindAllSubmatch(body, 64) {
			urlMatch := liveFileURL.FindSubmatch(block[1])
			typeMatch := liveRelType.FindSubmatch(block[1])
			if urlMatch == nil || typeMatch == nil {
				continue
			}
			rel, _ := strconv.Atoi(string(typeMatch[1]))
			kind := ""
			switch rel {
			case 15, 23:
				kind = "icon"
			case 25:
				kind = "background"
			case 27:
				kind = "banner"
			}
			assetURL := strings.TrimSpace(string(urlMatch[1]))
			if kind == "" || !p.fetcher().hostAllowed(hostOf(assetURL)) {
				continue
			}
			result.Artwork = append(result.Artwork,
				ArtworkCandidate{Kind: kind, URL: assetURL, ProviderRef: titleID})
		}
	}
	return result, nil
}

func (p *XboxCDN) FetchArtwork(ctx context.Context, c ArtworkCandidate) ([]byte, error) {
	body, _, err := p.fetcher().Fetch(ctx, c.URL, imageHeaders(), maxImageBytes)
	return body, err
}

// ---- RomM ----------------------------------------------------------------
// Operator-configured RomM instance (typically on the LAN, hence
// AllowPrivate). Authentication is HTTP Basic when a username is set,
// otherwise a Bearer token. Search uses RomM's /api/roms search_term
// parameter; artwork paths are resolved against the configured base and
// only that host is ever contacted.

type RomM struct {
	BaseURL  string
	Username string
	Secret   string
	Fetcher  *Fetcher
}

func (p *RomM) Name() string { return "romm" }

func (p *RomM) base() (*url.URL, error) {
	u, err := url.Parse(strings.TrimSuffix(strings.TrimSpace(p.BaseURL), "/"))
	if err != nil || u.Hostname() == "" || u.User != nil ||
		(u.Scheme != "http" && u.Scheme != "https") || u.RawQuery != "" || u.Fragment != "" {
		return nil, ErrUntrusted
	}
	return u, nil
}

func (p *RomM) fetcher() (*Fetcher, error) {
	if p.Fetcher != nil {
		return p.Fetcher, nil
	}
	u, err := p.base()
	if err != nil {
		return nil, err
	}
	return &Fetcher{
		AllowedHosts: []string{u.Hostname()},
		AllowPrivate: true,
		AllowHTTP:    true,
	}, nil
}

func (p *RomM) headers(json bool) http.Header {
	h := imageHeaders()
	if json {
		h = jsonHeaders()
	}
	if p.Secret != "" {
		if p.Username != "" {
			h.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString(
				[]byte(p.Username+":"+p.Secret)))
		} else {
			h.Set("Authorization", "Bearer "+p.Secret)
		}
	}
	return h
}

func (p *RomM) Test(ctx context.Context) error {
	u, err := p.base()
	if err != nil {
		return err
	}
	f, err := p.fetcher()
	if err != nil {
		return err
	}
	_, _, err = f.Fetch(ctx, u.String()+"/api/platforms", p.headers(true), maxJSONBytes)
	return err
}

type rommRom struct {
	ID             json.Number `json:"id"`
	Name           string      `json:"name"`
	Summary        string      `json:"summary"`
	PathCoverLarge string      `json:"path_cover_large"`
	PathCoverSmall string      `json:"path_cover_small"`
	URLCover       string      `json:"url_cover"`
	Metadatum      *struct {
		Genres    []string `json:"genres"`
		Companies []string `json:"companies"`
	} `json:"metadatum"`
}

func (p *RomM) Lookup(ctx context.Context, q Query) (Result, error) {
	u, err := p.base()
	if err != nil {
		return Result{}, err
	}
	f, err := p.fetcher()
	if err != nil {
		return Result{}, err
	}
	term := strings.TrimSpace(q.Name)
	if term == "" {
		term = q.TitleID
	}
	if term == "" {
		return Result{}, ErrNotFound
	}
	search := u.String() + "/api/roms?search_term=" + url.QueryEscape(term) + "&limit=25"
	body, _, err := f.Fetch(ctx, search, p.headers(true), maxJSONBytes)
	if err != nil {
		return Result{}, err
	}
	var roms []rommRom
	var wrapped struct {
		Items []rommRom `json:"items"`
	}
	if json.Unmarshal(body, &wrapped) == nil && wrapped.Items != nil {
		roms = wrapped.Items
	} else if json.Unmarshal(body, &roms) != nil {
		return Result{}, ErrMalformed
	}
	if len(roms) == 0 {
		return Result{}, ErrNotFound
	}
	// Prefer an exact normalized-name match; a lone result is accepted,
	// anything else is ambiguous and must not guess.
	chosen := -1
	for i, rom := range roms {
		if normalizeName(rom.Name) == normalizeName(term) && term != q.TitleID {
			chosen = i
			break
		}
	}
	if chosen < 0 {
		if len(roms) != 1 {
			return Result{}, ErrNotFound
		}
		chosen = 0
	}
	rom := roms[chosen]
	result := Result{
		CanonicalTitle: strings.TrimSpace(rom.Name),
		Description:    strings.TrimSpace(rom.Summary),
		ProviderRef:    rom.ID.String(),
	}
	if rom.Metadatum != nil && len(rom.Metadatum.Companies) > 0 {
		result.Publisher = rom.Metadatum.Companies[0]
	}
	resolve := func(raw string) string {
		if raw == "" {
			return ""
		}
		ref, err := url.Parse(raw)
		if err != nil {
			return ""
		}
		abs := u.ResolveReference(ref)
		if !strings.EqualFold(abs.Hostname(), u.Hostname()) {
			return "" // artwork must come from the configured RomM host
		}
		return abs.String()
	}
	if cover := resolve(firstNonEmpty(rom.PathCoverLarge, rom.URLCover)); cover != "" {
		result.Artwork = append(result.Artwork,
			ArtworkCandidate{Kind: "cover", URL: cover, ProviderRef: rom.ID.String()})
	}
	if icon := resolve(rom.PathCoverSmall); icon != "" {
		result.Artwork = append(result.Artwork,
			ArtworkCandidate{Kind: "icon", URL: icon, ProviderRef: rom.ID.String()})
	}
	if result.CanonicalTitle == "" && len(result.Artwork) == 0 {
		return Result{}, ErrNotFound
	}
	return result, nil
}

func (p *RomM) FetchArtwork(ctx context.Context, c ArtworkCandidate) ([]byte, error) {
	f, err := p.fetcher()
	if err != nil {
		return nil, err
	}
	body, _, err := f.Fetch(ctx, c.URL, p.headers(false), maxImageBytes)
	return body, err
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}
