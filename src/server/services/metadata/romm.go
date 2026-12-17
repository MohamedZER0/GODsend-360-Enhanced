package metadata

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/image/webp"
)

// ---- RomM ----------------------------------------------------------------
// Operator-configured RomM instance (typically on the LAN, hence
// AllowPrivate). Authentication is HTTP Basic when a username is set,
// otherwise a Bearer token (OAuth or a long-lived rmm_ client token);
// both are documented RomM auth modes. Credentials are only ever sent to
// the configured host.
//
// API shape (RomM docs 5.5 / source, checked 2026-12-17):
//   - GET /api/platforms -> [{id, slug, fs_slug, name, igdb_id, ...}].
//     Xbox 360 is slug/fs_slug "xbox360" (IGDB platform id 12). The
//     platform row id is instance-specific, so it is resolved per
//     instance and search is restricted to it; an instance with no
//     Xbox 360 platform is reported, not searched across all platforms.
//   - GET /api/roms?search_term=...&platform_ids=<id>&limit=25 ->
//     {items:[rom,...], total, ...} (older versions: platform_id +
//     size/cursor, or a bare array). Both parameter spellings are sent;
//     unknown parameters are ignored by the server, and results are
//     additionally filtered client-side by platform.
//   - Rom fields: id, name, fs_name_no_tags, alternative_names, summary,
//     platform_id, platform_slug, path_cover_large, path_cover_small,
//     url_cover, metadatum{genres, companies, publishers, developers,
//     first_release_date (epoch ms in current versions, s in older)}.
//   - path_cover_* are absolute paths on the RomM host, e.g.
//     "/assets/romm/resources/roms/<platform>/<rom>/cover/big.png?ts=
//     2026-01-10 22:28:27" (note the unescaped space in ts). They are
//     resolved under the configured base path so reverse-proxy subpath
//     deployments keep working, and the query is re-escaped.
//   - url_cover is an external provider URL (IGDB/SteamGridDB/...). It
//     is only used when AllowExternalArtwork is explicitly enabled, is
//     fetched over HTTPS with no RomM credentials, and is marked
//     ArtworkCandidate.External.
//   - Covers are stored as PNG/JPEG with generated WebP siblings (the
//     RomM frontend rewrites .png -> .webp when the browser supports
//     it). A WebP cover is returned as-is when it decodes (lossy,
//     lossless or alpha-bearing still, via golang.org/x/image/webp) and
//     the artwork cache re-encodes it to JPEG/PNG. Only a WebP the
//     decoder cannot handle (animated or malformed) falls back to the
//     .png/.jpg sibling on the same host, and only then reports
//     ErrUnsupportedMedia.

type RomM struct {
	BaseURL  string
	Username string
	Secret   string
	Fetcher  *Fetcher
	// AllowExternalArtwork opts in to fetching url_cover from third-party
	// hosts when RomM has no local cover. Default off. RomM credentials
	// are never sent to external hosts.
	AllowExternalArtwork bool
	// PlatformSlug overrides the Xbox 360 platform slug/fs_slug to match
	// (default "xbox360"), for instances with a custom platform binding.
	PlatformSlug string
	// PlatformID, when > 0, skips platform resolution and searches this
	// RomM platform row directly.
	PlatformID int64

	health   healthState
	mu       sync.Mutex
	platform int64 // resolved Xbox 360 platform id, cached per instance
}

func (p *RomM) Name() string { return "romm" }

func (p *RomM) Health() Health { return p.health.snapshot(false, "") }

func (p *RomM) base() (*url.URL, error) {
	u, err := url.Parse(strings.TrimSuffix(strings.TrimSpace(p.BaseURL), "/"))
	if err != nil || u.Hostname() == "" || u.User != nil ||
		(u.Scheme != "http" && u.Scheme != "https") || u.RawQuery != "" || u.Fragment != "" {
		return nil, providerError(p.Name(), "config", KindUntrusted, "invalid RomM base URL")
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

func (p *RomM) headers(jsonContent bool) http.Header {
	h := imageHeaders()
	if jsonContent {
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

func (p *RomM) platformSlug() string {
	if slug := strings.TrimSpace(p.PlatformSlug); slug != "" {
		return strings.ToLower(slug)
	}
	return "xbox360"
}

type rommPlatform struct {
	ID     int64  `json:"id"`
	Slug   string `json:"slug"`
	FSSlug string `json:"fs_slug"`
	Name   string `json:"name"`
	IGDBID *int64 `json:"igdb_id"`
}

// resolvePlatform finds the Xbox 360 platform row id on this instance.
// Matching order: slug/fs_slug, then display name, then IGDB id 12.
func (p *RomM) resolvePlatform(ctx context.Context) (int64, error) {
	if p.PlatformID > 0 {
		return p.PlatformID, nil
	}
	p.mu.Lock()
	cached := p.platform
	p.mu.Unlock()
	if cached > 0 {
		return cached, nil
	}
	u, err := p.base()
	if err != nil {
		return 0, err
	}
	f, err := p.fetcher()
	if err != nil {
		return 0, err
	}
	body, _, err := f.Fetch(ctx, u.String()+"/api/platforms", p.headers(true), maxJSONBytes)
	if err != nil {
		return 0, withProvider(err, p.Name(), "platforms")
	}
	var platforms []rommPlatform
	var wrapped struct {
		Items []rommPlatform `json:"items"`
	}
	if json.Unmarshal(body, &wrapped) == nil && wrapped.Items != nil {
		platforms = wrapped.Items
	} else if json.Unmarshal(body, &platforms) != nil {
		return 0, providerError(p.Name(), "platforms", KindMalformed, "platform list is not the expected JSON")
	}
	slug := p.platformSlug()
	var byName, byIGDB int64
	for _, platform := range platforms {
		if platform.ID <= 0 {
			continue
		}
		if strings.EqualFold(platform.Slug, slug) || strings.EqualFold(platform.FSSlug, slug) {
			p.cachePlatform(platform.ID)
			return platform.ID, nil
		}
		if normalizeName(platform.Name) == "xbox360" && byName == 0 {
			byName = platform.ID
		}
		if platform.IGDBID != nil && *platform.IGDBID == 12 && byIGDB == 0 {
			byIGDB = platform.ID
		}
	}
	if id := firstPositive(byName, byIGDB); id > 0 {
		p.cachePlatform(id)
		return id, nil
	}
	return 0, providerError(p.Name(), "platforms", KindNotFound,
		"no Xbox 360 platform (slug "+slug+") on this RomM instance")
}

func (p *RomM) cachePlatform(id int64) {
	p.mu.Lock()
	p.platform = id
	p.mu.Unlock()
}

func firstPositive(values ...int64) int64 {
	for _, v := range values {
		if v > 0 {
			return v
		}
	}
	return 0
}

func (p *RomM) Test(ctx context.Context) error {
	// A useful connection test: reachable, authenticated, and actually
	// carrying an Xbox 360 platform to search.
	if _, err := p.resolvePlatform(ctx); err != nil {
		p.health.recordFailure(KindOf(err).String(), time.Now())
		return err
	}
	p.health.recordSuccess("")
	return nil
}

type rommRom struct {
	ID               json.Number `json:"id"`
	Name             string      `json:"name"`
	FSNameNoTags     string      `json:"fs_name_no_tags"`
	AlternativeNames []string    `json:"alternative_names"`
	Summary          string      `json:"summary"`
	PlatformID       int64       `json:"platform_id"`
	PlatformSlug     string      `json:"platform_slug"`
	PathCoverLarge   *string     `json:"path_cover_large"`
	PathCoverSmall   *string     `json:"path_cover_small"`
	URLCover         *string     `json:"url_cover"`
	Metadatum        *struct {
		Genres           []string    `json:"genres"`
		Companies        []string    `json:"companies"`
		Publishers       []string    `json:"publishers"`
		Developers       []string    `json:"developers"`
		FirstReleaseDate json.Number `json:"first_release_date"`
	} `json:"metadatum"`
}

func (r rommRom) names() []string {
	names := []string{r.Name, r.FSNameNoTags}
	return append(names, r.AlternativeNames...)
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
		return Result{}, providerError(p.Name(), "search", KindNotFound, "RomM search needs a title name")
	}
	platformID, err := p.resolvePlatform(ctx)
	if err != nil {
		p.health.recordFailure(KindOf(err).String(), time.Now())
		return Result{}, err
	}
	params := url.Values{}
	params.Set("search_term", term)
	// Current RomM: platform_ids + limit. Older RomM: platform_id +
	// size. Sending both spellings is harmless; results are also
	// filtered client-side below.
	params.Set("platform_ids", strconv.FormatInt(platformID, 10))
	params.Set("platform_id", strconv.FormatInt(platformID, 10))
	params.Set("limit", "25")
	params.Set("size", "25")
	params.Set("with_provider_metadata", "false")
	body, _, err := f.Fetch(ctx, u.String()+"/api/roms?"+params.Encode(), p.headers(true), maxJSONBytes)
	if err != nil {
		err = withProvider(err, p.Name(), "search")
		p.health.recordFailure(KindOf(err).String(), time.Now())
		return Result{}, err
	}
	var roms []rommRom
	var wrapped struct {
		Items []rommRom `json:"items"`
	}
	if json.Unmarshal(body, &wrapped) == nil && wrapped.Items != nil {
		roms = wrapped.Items
	} else if json.Unmarshal(body, &roms) != nil {
		return Result{}, providerError(p.Name(), "search", KindMalformed, "rom list is not the expected JSON")
	}
	// Restrict to the Xbox 360 platform even if the server ignored the
	// platform parameter (older versions, proxies).
	slug := p.platformSlug()
	filtered := roms[:0]
	for _, rom := range roms {
		if rom.PlatformID != 0 && rom.PlatformID != platformID {
			continue
		}
		if rom.PlatformSlug != "" && !strings.EqualFold(rom.PlatformSlug, slug) &&
			normalizeName(rom.PlatformSlug) != "xbox360" {
			continue
		}
		filtered = append(filtered, rom)
	}
	roms = filtered
	if len(roms) == 0 {
		return Result{}, providerError(p.Name(), "search", KindNotFound, "")
	}
	// Prefer an exact normalized-name match; a lone result is accepted,
	// anything else is ambiguous and must not guess.
	chosen := -1
	for i, rom := range roms {
		for _, name := range rom.names() {
			if name != "" && normalizeName(name) == normalizeName(term) {
				chosen = i
				break
			}
		}
		if chosen >= 0 {
			break
		}
	}
	if chosen < 0 {
		if len(roms) != 1 {
			return Result{}, providerError(p.Name(), "search", KindNotFound,
				"ambiguous RomM match ("+WarnAmbiguous+")")
		}
		chosen = 0
	}
	rom := roms[chosen]
	result := Result{
		CanonicalTitle: strings.TrimSpace(firstNonEmpty(rom.Name, rom.FSNameNoTags)),
		Description:    strings.TrimSpace(rom.Summary),
		ProviderRef:    rom.ID.String(),
	}
	if rom.Metadatum != nil {
		result.Publisher = firstNonEmpty(append(rom.Metadatum.Publishers, rom.Metadatum.Companies...)...)
		result.Developer = firstNonEmpty(rom.Metadatum.Developers...)
		result.ReleaseDate = rommReleaseDate(rom.Metadatum.FirstReleaseDate)
	}

	large := p.resolveArtwork(u, deref(rom.PathCoverLarge))
	small := p.resolveArtwork(u, deref(rom.PathCoverSmall))
	cover := firstNonEmpty(large, small)
	if cover != "" {
		result.Artwork = append(result.Artwork,
			ArtworkCandidate{Kind: "cover", URL: cover, ProviderRef: rom.ID.String()})
	}
	if small != "" && small != cover {
		result.Artwork = append(result.Artwork,
			ArtworkCandidate{Kind: "icon", URL: small, ProviderRef: rom.ID.String()})
	}
	if cover == "" && deref(rom.URLCover) != "" {
		if external := p.externalArtworkURL(deref(rom.URLCover)); external != "" {
			if p.AllowExternalArtwork {
				result.Artwork = append(result.Artwork, ArtworkCandidate{
					Kind: "cover", URL: external, ProviderRef: rom.ID.String(), External: true,
				})
			} else {
				result.warn(WarnExternalSkipped)
			}
		}
	}
	if result.CanonicalTitle == "" && len(result.Artwork) == 0 {
		return Result{}, providerError(p.Name(), "search", KindNotFound, "")
	}
	if len(result.Artwork) == 0 {
		// Metadata-only is a partial success, never a complete one:
		// this is exactly the Phase 5A "RomM metadata OK, no covers"
		// case and the API layer must be able to say so.
		result.warn(WarnNoArtwork)
	}
	p.health.recordSuccess("")
	return result, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// rommReleaseDate converts metadatum.first_release_date (epoch ms in
// current RomM, epoch s in older) to YYYY-MM-DD.
func rommReleaseDate(n json.Number) string {
	v, err := n.Int64()
	if err != nil || v <= 0 {
		return ""
	}
	if v > 1_000_000_000_000 { // milliseconds
		v /= 1000
	}
	return time.Unix(v, 0).UTC().Format("2006-01-02")
}

// resolveArtwork turns a RomM cover path/URL into an absolute URL on the
// configured host, or "" if it points anywhere else. Absolute paths are
// joined under the base path (reverse-proxy subpaths), relative paths
// resolve against the base, protocol-relative and absolute URLs must
// match the configured host, and the query is re-escaped (RomM emits an
// unescaped space in ?ts=...).
func (p *RomM) resolveArtwork(base *url.URL, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	ref, err := url.Parse(raw)
	if err != nil || ref.User != nil {
		return ""
	}
	var abs *url.URL
	switch {
	case ref.Host != "":
		// Absolute or protocol-relative URL: same host only.
		if !strings.EqualFold(ref.Hostname(), base.Hostname()) {
			return ""
		}
		abs = &url.URL{
			Scheme: base.Scheme, Host: base.Host,
			Path: ref.Path, RawQuery: ref.RawQuery,
		}
	case strings.HasPrefix(ref.Path, "/"):
		abs = &url.URL{
			Scheme: base.Scheme, Host: base.Host,
			Path:     strings.TrimSuffix(base.Path, "/") + ref.Path,
			RawQuery: ref.RawQuery,
		}
	default:
		abs = base.ResolveReference(ref)
		if !strings.EqualFold(abs.Hostname(), base.Hostname()) {
			return ""
		}
	}
	abs.Fragment = ""
	// Re-escape the query through Values so spaces and friends in ts=
	// become valid; unparseable queries are dropped, not forwarded raw.
	if abs.RawQuery != "" {
		if values, err := url.ParseQuery(abs.RawQuery); err == nil {
			abs.RawQuery = values.Encode()
		} else {
			abs.RawQuery = ""
		}
	}
	return abs.String()
}

// externalArtworkURL validates an opt-in third-party cover URL: HTTPS,
// no userinfo, non-empty host. The Fetcher still applies public-address
// pinning at fetch time.
func (p *RomM) externalArtworkURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return ""
	}
	u.Fragment = ""
	return u.String()
}

func isWebP(data []byte) bool {
	return len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP"
}

func isJPEGOrPNG(data []byte) bool {
	return bytes.HasPrefix(data, []byte{0xFF, 0xD8, 0xFF}) ||
		bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'})
}

func (p *RomM) FetchArtwork(ctx context.Context, c ArtworkCandidate) ([]byte, error) {
	u, err := p.base()
	if err != nil {
		return nil, err
	}
	if c.External {
		if !p.AllowExternalArtwork {
			return nil, providerError(p.Name(), "artwork", KindUntrusted, "external artwork is not enabled")
		}
		external := p.externalArtworkURL(c.URL)
		if external == "" || strings.EqualFold(hostOf(external), u.Hostname()) {
			return nil, providerError(p.Name(), "artwork", KindUntrusted, "invalid external artwork URL")
		}
		// No credentials, public addresses only, HTTPS default port.
		f := &Fetcher{AllowedHosts: []string{hostOf(external)}}
		if p.Fetcher != nil {
			// Test seam: keep the mock reachable but still send no auth.
			f = p.Fetcher
		}
		body, _, err := f.Fetch(ctx, external, imageHeaders(), maxImageBytes)
		if err != nil {
			return nil, withProvider(err, p.Name(), "artwork")
		}
		return p.checkArtworkBytes(body)
	}
	// Local artwork: must resolve onto the configured host; only then
	// are RomM credentials attached.
	resolved := p.resolveArtwork(u, c.URL)
	if resolved == "" {
		return nil, providerError(p.Name(), "artwork", KindUntrusted, "artwork is not on the configured RomM host")
	}
	f, err := p.fetcher()
	if err != nil {
		return nil, err
	}
	body, contentType, err := f.Fetch(ctx, resolved, p.headers(false), maxImageBytes)
	if err != nil {
		return nil, withProvider(err, p.Name(), "artwork")
	}
	if strings.Contains(contentType, "text/html") && !isJPEGOrPNG(body) && !isWebP(body) {
		// A login page served with 200: the asset route did not accept
		// our credentials. Report auth, not a silent store failure.
		return nil, providerError(p.Name(), "artwork", KindAuth, "RomM returned a login page for artwork")
	}
	if isWebP(body) {
		if decodableWebP(body) {
			// The cache re-encodes WebP to JPEG/PNG on store.
			return body, nil
		}
		// Animated/malformed WebP: RomM keeps PNG/JPEG originals next
		// to generated WebP siblings; try those before giving up.
		for _, ext := range []string{".png", ".jpg"} {
			sibling := swapExtension(resolved, ext)
			if sibling == "" || sibling == resolved {
				continue
			}
			data, _, err := f.Fetch(ctx, sibling, p.headers(false), maxImageBytes)
			if err == nil && isJPEGOrPNG(data) {
				return data, nil
			}
		}
		return nil, providerError(p.Name(), "artwork", KindUnsupportedMedia,
			"RomM cover is WebP the cache cannot decode and no PNG/JPEG sibling exists")
	}
	return p.checkArtworkBytes(body)
}

func (p *RomM) checkArtworkBytes(body []byte) ([]byte, error) {
	if isWebP(body) {
		if decodableWebP(body) {
			return body, nil
		}
		return nil, providerError(p.Name(), "artwork", KindUnsupportedMedia, "artwork is WebP the cache cannot decode")
	}
	if !isJPEGOrPNG(body) {
		return nil, providerError(p.Name(), "artwork", KindUnsupportedMedia, "artwork is not JPEG, PNG or WebP")
	}
	return body, nil
}

// decodableWebP reports whether body is a WebP still the artwork cache
// can store. Magic bytes alone cannot distinguish lossy/lossless/alpha
// stills (supported by golang.org/x/image/webp) from animated or
// malformed WebP (rejected by the decoder), so this probes with a real
// decode. Header dimensions are bounded before decoding, mirroring
// library.ValidateArtworkImage (8..4096 per side, at most 16 Mpx; the
// byte bound is the Fetcher's maxImageBytes), so the probe cannot force
// an oversized allocation and an out-of-bounds cover still gets the
// PNG/JPEG sibling fallback instead of failing later at store time.
// Keep these bounds in sync with the artwork cache.
func decodableWebP(body []byte) bool {
	cfg, err := webp.DecodeConfig(bytes.NewReader(body))
	if err != nil || cfg.Width < 8 || cfg.Height < 8 ||
		cfg.Width > 4096 || cfg.Height > 4096 ||
		int64(cfg.Width)*int64(cfg.Height) > 16<<20 {
		return false
	}
	_, err = webp.Decode(bytes.NewReader(body))
	return err == nil
}

func swapExtension(rawURL, ext string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	dot := strings.LastIndex(u.Path, ".")
	slash := strings.LastIndex(u.Path, "/")
	if dot <= slash {
		return ""
	}
	u.Path = u.Path[:dot] + ext
	return u.String()
}
