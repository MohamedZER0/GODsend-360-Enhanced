package metadata

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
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
	// Only formats the artwork cache can store. In particular this does
	// not invite WebP, which the cache cannot decode (see RomM).
	h.Set("Accept", "image/jpeg,image/png")
	return h
}

// healthState tracks the last outcome of a provider for Health() and, for
// XboxCDN, failure backoff so a dead legacy endpoint is not hammered once
// per title in a batch refresh.
type healthState struct {
	mu          sync.Mutex
	status      HealthStatus
	detail      string
	checkedAt   time.Time
	failures    int
	backoffTill time.Time
}

func (h *healthState) recordSuccess(detail string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.status = HealthOK
	h.detail = detail
	h.checkedAt = time.Now()
	h.failures = 0
	h.backoffTill = time.Time{}
}

// recordFailure notes a failure and returns the backoff now in effect.
// Backoff grows 1m, 2m, 4m ... capped at 30m.
func (h *healthState) recordFailure(detail string, now time.Time) time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.status = HealthUnavailable
	h.detail = detail
	h.checkedAt = now
	h.failures++
	backoff := time.Minute << min(h.failures-1, 5)
	if backoff > 30*time.Minute {
		backoff = 30 * time.Minute
	}
	h.backoffTill = now.Add(backoff)
	return backoff
}

func (h *healthState) snapshot(legacy bool, legacyDetail string) Health {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := Health{
		Status:    h.status,
		Detail:    h.detail,
		Legacy:    legacy,
		CheckedAt: h.checkedAt,
	}
	if out.Status == "" {
		out.Status = HealthUnknown
	}
	if legacy && legacyDetail != "" {
		if out.Detail != "" {
			out.Detail += "; "
		}
		out.Detail += legacyDetail
	}
	if remaining := time.Until(h.backoffTill); remaining > 0 {
		out.RetryAfter = remaining
	}
	return out
}

func (h *healthState) inBackoff(now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return now.Before(h.backoffTill)
}

// flexTitleID accepts a Title ID as an 8-hex string ("415608C3"), a decimal
// string ("1096157379", as Xbox CDN's live:titleId emits) or a JSON number,
// and normalises to upper-case hex. Empty/invalid values yield "".
type flexTitleID string

func (f *flexTitleID) UnmarshalJSON(data []byte) error {
	*f = flexTitleID(parseTitleIDValue(string(data)))
	return nil
}

func parseTitleIDValue(raw string) string {
	raw = strings.Trim(strings.TrimSpace(raw), `"`)
	if raw == "" || raw == "null" {
		return ""
	}
	if validTitleID(raw) {
		return strings.ToUpper(raw)
	}
	// Decimal form. Only accept values that fit in 32 bits and are not
	// the invalid all-zero/all-ones IDs; an 8-digit all-numeric string
	// is ambiguous with hex, so hex (handled above) wins.
	if n, err := strconv.ParseUint(raw, 10, 32); err == nil && n != 0 && n != 0xFFFFFFFF {
		return fmt.Sprintf("%08X", n)
	}
	return ""
}

// flexFloat accepts a JSON number, a numeric string ("4", as XboxUnity's
// rating emits) or null.
type flexFloat float64

func (f *flexFloat) UnmarshalJSON(data []byte) error {
	raw := strings.Trim(strings.TrimSpace(string(data)), `"`)
	if raw == "" || raw == "null" {
		*f = 0
		return nil
	}
	n, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		*f = 0 // a junk rating must not sink the whole response
		return nil
	}
	*f = flexFloat(n)
	return nil
}

// flexBool accepts a JSON bool, a number, or a string ("1"/"true"/"0").
type flexBool bool

func (f *flexBool) UnmarshalJSON(data []byte) error {
	raw := strings.ToLower(strings.Trim(strings.TrimSpace(string(data)), `"`))
	*f = flexBool(raw == "true" || raw == "1" || raw == "yes")
	return nil
}

// ---- XboxUnity -----------------------------------------------------------
// Reuses the interfaces the original GODsend already relies on
// (services/title_lookup.go TitleList search and electron coverArtService
// /api/Covers), upgraded to HTTPS and restricted to xboxunity.net hosts.
//
// Live-verified 2026-12-17 (Title IDs 5345080E, 415608C3, 57520828):
//   - GET https://xboxunity.net/api/Covers/<TITLEID> -> 200
//     application/json, a bare array of rows:
//     {titleid:"415608C3" (hex string), name, official:bool,
//      filesize:"503185" (string), url/front/thumbnail:
//      "http://assets.xboxunity.net/api/boxart{,front,sm}/<id>",
//      author:"41988", uploaddate, rating:"4"|null (STRING or null),
//      link:"1"}. Unknown IDs return 200 with [].
//     The string rating is what broke Phase 5A: unmarshalling it into a
//     float64 failed the whole response as malformed_response.
//   - Artwork URLs are plain HTTP on assets.xboxunity.net, but the same
//     paths serve 200 image/jpeg over HTTPS, so trusted XboxUnity hosts
//     are upgraded to HTTPS. Cover rows pointing at third-party hosts are
//     dropped rather than fetched.
//   - GET https://xboxunity.net/Resources/Lib/TitleList.php?search=<ID>
//     -> 200 text/html content type with a JSON body
//     {Items:[{TitleID,Name,TitleType:"360",Covers:"52",...}],Count,...}.
//   - The service is slow (about 11s per request when measured); the
//     Fetcher timeout covers it, and partial results keep one slow or
//     failing sub-request from discarding the other.

type XboxUnity struct {
	BaseURL string // test seam; empty means https://xboxunity.net
	Fetcher *Fetcher

	health healthState
	// tuHealth backs off title-update requests independently so a
	// failing TU endpoint does not block artwork and vice versa.
	tuHealth healthState
}

func (p *XboxUnity) Name() string { return "xboxunity" }

func (p *XboxUnity) Health() Health { return p.health.snapshot(false, "") }

// knownTitleID is a long-lived, cover-rich title used for connection
// tests so Test validates the real response schema instead of an empty
// result for an invalid ID.
const xboxUnityTestTitleID = "415608C3"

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

// trustedArtworkURL upgrades plain-HTTP artwork on trusted XboxUnity hosts
// to HTTPS and rejects anything else. Relative URLs resolve against the
// provider base.
func (p *XboxUnity) trustedArtworkURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil {
		return ""
	}
	if u.Host == "" {
		base, err := url.Parse(p.base() + "/")
		if err != nil {
			return ""
		}
		u = base.ResolveReference(u)
	}
	if !p.fetcher().hostAllowed(u.Hostname()) {
		return ""
	}
	switch u.Scheme {
	case "https":
	case "http":
		// Upgrade trusted XboxUnity hosts to HTTPS (assets.* verified
		// to serve the same paths over HTTPS). Plain HTTP is otherwise
		// only kept for loopback mock servers in tests; production
		// allowlists contain only XboxUnity hosts.
		host := strings.ToLower(u.Hostname())
		switch {
		case host == "xboxunity.net" || strings.HasSuffix(host, ".xboxunity.net"):
			u.Scheme = "https"
		case isLoopbackHost(host):
		default:
			return ""
		}
	default:
		return ""
	}
	u.Fragment = ""
	return u.String()
}

type xboxUnityCoverRow struct {
	TitleID    flexTitleID `json:"titleid"`
	TitleIDAlt flexTitleID `json:"TitleID"`
	Name       string      `json:"name"`
	Front      string      `json:"front"`
	Thumbnail  string      `json:"thumbnail"`
	URL        string      `json:"url"`
	Official   flexBool    `json:"official"`
	Rating     flexFloat   `json:"rating"`
}

func (r xboxUnityCoverRow) titleID() string {
	if r.TitleID != "" {
		return string(r.TitleID)
	}
	return string(r.TitleIDAlt)
}

func (p *XboxUnity) fetchCovers(ctx context.Context, titleID string) ([]xboxUnityCoverRow, error) {
	body, _, err := p.fetcher().Fetch(ctx, p.base()+"/api/Covers/"+titleID, jsonHeaders(), maxJSONBytes)
	if err != nil {
		return nil, withProvider(err, p.Name(), "covers")
	}
	var rows []xboxUnityCoverRow
	if json.Unmarshal(body, &rows) != nil {
		return nil, providerError(p.Name(), "covers", KindMalformed, "cover list is not the expected JSON array")
	}
	return rows, nil
}

func (p *XboxUnity) Test(ctx context.Context) error {
	rows, err := p.fetchCovers(ctx, xboxUnityTestTitleID)
	if err != nil {
		p.health.recordFailure(KindOf(err).String(), time.Now())
		return err
	}
	if len(rows) == 0 {
		err := providerError(p.Name(), "covers", KindUnavailable, "known title returned no covers")
		p.health.recordFailure("empty cover list for known title", time.Now())
		return err
	}
	p.health.recordSuccess("")
	return nil
}

func (p *XboxUnity) Lookup(ctx context.Context, q Query) (Result, error) {
	if !validTitleID(q.TitleID) {
		return Result{}, providerError(p.Name(), "lookup", KindNotFound, "invalid title id")
	}
	titleID := strings.ToUpper(q.TitleID)
	result := Result{ProviderRef: titleID}
	var titleErr, coversErr error

	// Canonical title from TitleList. A failure here must not discard
	// artwork, and vice versa: collect both, then decide.
	body, _, err := p.fetcher().Fetch(ctx,
		p.base()+"/Resources/Lib/TitleList.php?search="+url.QueryEscape(titleID), jsonHeaders(), maxJSONBytes)
	switch {
	case err == nil:
		var list struct {
			Items []struct {
				Name    string      `json:"Name"`
				TitleID flexTitleID `json:"TitleID"`
			} `json:"Items"`
		}
		if json.Unmarshal(body, &list) != nil {
			titleErr = providerError(p.Name(), "title", KindMalformed, "title list is not the expected JSON")
		} else {
			for _, item := range list.Items {
				if item.TitleID == "" || string(item.TitleID) == titleID {
					result.CanonicalTitle = strings.TrimSpace(item.Name)
					break
				}
			}
		}
	case errors.Is(err, ErrNotFound):
		// No title entry; covers may still exist.
	default:
		titleErr = withProvider(err, p.Name(), "title")
	}

	rows, err := p.fetchCovers(ctx, titleID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		coversErr = err
	}
	if err == nil {
		sort.SliceStable(rows, func(a, b int) bool {
			if rows[a].Official != rows[b].Official {
				return bool(rows[a].Official)
			}
			return rows[a].Rating > rows[b].Rating
		})
		seen := map[string]bool{}
		add := func(kind, raw string) {
			candURL := p.trustedArtworkURL(raw)
			if candURL == "" || seen[kind+"\x00"+candURL] {
				return
			}
			seen[kind+"\x00"+candURL] = true
			result.Artwork = append(result.Artwork,
				ArtworkCandidate{Kind: kind, URL: candURL, ProviderRef: titleID})
		}
		for _, row := range rows {
			if rowTitle := row.titleID(); rowTitle != "" && rowTitle != titleID {
				continue // never attach another title's artwork
			}
			if result.CanonicalTitle == "" {
				result.CanonicalTitle = strings.TrimSpace(row.Name)
			}
			// front is the portrait cover Aurora shows; url is the full
			// box wrap, kept as a later cover candidate; thumbnail is
			// the small icon.
			add("cover", row.Front)
			add("cover", row.URL)
			add("icon", row.Thumbnail)
			if len(result.Artwork) >= 8 {
				break
			}
		}
	}

	if result.CanonicalTitle == "" && len(result.Artwork) == 0 {
		// Nothing usable. Surface the more informative failure: a
		// malformed/unavailable covers response over a title failure,
		// and either over a plain not-found.
		if coversErr != nil {
			p.health.recordFailure(KindOf(coversErr).String(), time.Now())
			return Result{}, coversErr
		}
		if titleErr != nil {
			p.health.recordFailure(KindOf(titleErr).String(), time.Now())
			return Result{}, titleErr
		}
		return Result{}, providerError(p.Name(), "lookup", KindNotFound, "")
	}
	if titleErr != nil {
		result.warn(WarnTitleLookupFailed)
	}
	if coversErr != nil {
		result.warn(WarnCoversFailed)
	}
	if len(result.Artwork) == 0 {
		result.warn(WarnNoArtwork)
	}
	p.health.recordSuccess("")
	return result, nil
}

func (p *XboxUnity) FetchArtwork(ctx context.Context, c ArtworkCandidate) ([]byte, error) {
	candURL := p.trustedArtworkURL(c.URL)
	if candURL == "" {
		return nil, providerError(p.Name(), "artwork", KindUntrusted, "artwork host is not a trusted XboxUnity host")
	}
	body, _, err := p.fetcher().Fetch(ctx, candURL, imageHeaders(), maxImageBytes)
	if err != nil {
		return nil, withProvider(err, p.Name(), "artwork")
	}
	return body, nil
}

// ---- Xbox CDN ------------------------------------------------------------
// Legacy Xbox 360 marketplace catalog, as used by the original
// coverArtService. Live-verified 2026-12-17 (5345080E, 415608C3, 57520828):
//   - GET https://catalog.xboxlive.com/Catalog/Catalog.asmx/Query?
//     methodName=FindGames&Names=MediaIds&Values=66acd000-77fe-1000-9115-
//     d802<TITLEID>&... -> 200 text/xml Atom feed (frozen; <updated>
//     2024-04-16), totalItems 1 for known titles, 0 for unknown. Entry
//     carries live:fullTitle, live:description, live:developer,
//     live:publisher, live:releaseDate and live:titleId as a DECIMAL
//     string. live:image rows carry live:relationshipType for the main
//     assets: 23 tile/icon, 25 background, 27 banner, 33 box art
//     (boxartsm.jpg + boxartlg.jpg); screenshots have no relationship
//     type. Phase 5A queried catalog-cdn.xboxlive.com over HTTPS, which
//     drops the connection (that host is HTTP-only), so every lookup
//     failed as provider_unavailable and discarded the cover candidate.
//   - Artwork lives on download.xbox.com over plain HTTP only: port 443
//     answers with plain HTTP (no TLS). The paths are predictable:
//     /content/images/66acd000-77fe-1000-9115-d802<titleid-lower>/<lcid>/
//     boxartlg.jpg, which gives a direct cover candidate independent of
//     the catalog query. Plain HTTP is an explicit operator opt-in
//     (AllowLegacyHTTPArtwork, off by default): only then is HTTP allowed,
//     and only for that exact host (Fetcher.AllowHTTPHosts). Catalog and
//     metadata queries stay on HTTPS either way. No credentials exist to
//     leak and none are ever sent over HTTP; the host allowlist,
//     public-address pinning, default-port rule and redirect
//     revalidation still apply, and the artwork cache re-encodes bounded
//     JPEG/PNG before storage.
//   - The old direct CoverArt endpoint
//     (catalog.xboxlive.com/Catalog/Product/CoverArt/<ID>/<locale>/1)
//     is discontinued: 404 text/html for every title/locale/size
//     variant tried, over both schemes. It is no longer used.

const xboxCDNLegacyDetail = "legacy Xbox 360 catalog (frozen 2024); CoverArt endpoint discontinued, artwork served over HTTP from download.xbox.com"

// LegacyHTTPArtworkHost is the only host plain-HTTP artwork may ever be
// fetched from, and only when the operator opted in.
const LegacyHTTPArtworkHost = "download.xbox.com"

// WarnLegacyHTTPArtworkDisabled is the Result warning code used when
// plain-HTTP artwork candidates were dropped because the operator has
// not enabled AllowLegacyHTTPArtwork. Stable and safe to surface.
const WarnLegacyHTTPArtworkDisabled = "legacy_http_artwork_disabled"

// legacyHTTPArtworkDisabledDetail is the sanitized detail carried by the
// typed (KindDisabled) error FetchArtwork returns for a blocked legacy
// HTTP cover, so the block is explicit rather than silent.
const legacyHTTPArtworkDisabledDetail = "legacy HTTP artwork is disabled; enable \"Allow legacy HTTP artwork\" in the Xbox CDN provider settings to fetch artwork over plain HTTP from download.xbox.com (catalog metadata uses HTTPS either way)"

type XboxCDN struct {
	Locale  string // default en-US
	BaseURL string // test seam for the catalog host
	Fetcher *Fetcher
	// AllowLegacyHTTPArtwork is an explicit operator opt-in, off by
	// default. When false, no artwork is fetched over plain HTTP: the
	// HTTPS catalog/metadata path still runs, HTTP artwork candidates
	// are dropped with WarnLegacyHTTPArtworkDisabled, and FetchArtwork
	// for an HTTP candidate fails with a typed KindDisabled error.
	// When true, plain HTTP is permitted only to the exact host
	// download.xbox.com under the Fetcher restrictions (host allowlist,
	// public-address pinning, default port, redirect revalidation,
	// bounded size), never with credentials, and the artwork cache
	// still validates and re-encodes JPEG/PNG downstream.
	AllowLegacyHTTPArtwork bool

	health healthState
	now    func() time.Time // test seam
}

func (p *XboxCDN) Name() string { return "xbox-cdn" }

func (p *XboxCDN) Health() Health {
	detail := xboxCDNLegacyDetail
	if p.AllowLegacyHTTPArtwork {
		detail += "; legacy HTTP artwork enabled for download.xbox.com only"
	} else {
		detail += "; legacy HTTP artwork disabled, so artwork from download.xbox.com is not fetched until \"Allow legacy HTTP artwork\" is enabled (catalog metadata still uses HTTPS)"
	}
	return p.health.snapshot(true, detail)
}

func (p *XboxCDN) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

func (p *XboxCDN) locale() string {
	if regexp.MustCompile(`^[a-z]{2}-[A-Z]{2}$`).MatchString(p.Locale) {
		return p.Locale
	}
	return "en-US"
}

// lcid maps a locale to the numeric folder used in download.xbox.com
// artwork paths (1033 is en-US, as seen in live feeds).
func (p *XboxCDN) lcid() string {
	switch p.locale() {
	case "en-GB":
		return "2057"
	case "ja-JP":
		return "1041"
	case "de-DE":
		return "1031"
	case "fr-FR":
		return "1036"
	case "es-ES":
		return "3082"
	case "it-IT":
		return "1040"
	case "pt-BR":
		return "1046"
	case "ko-KR":
		return "1042"
	case "zh-CN":
		return "2052"
	case "zh-TW":
		return "1028"
	case "ru-RU":
		return "1049"
	case "pl-PL":
		return "1045"
	default:
		return "1033"
	}
}

// fetcher returns the effective Fetcher. The operator opt-in is enforced
// here as well as at candidate/fetch time, so redirects cannot smuggle
// plain HTTP past the setting: with the opt-in off, no host is HTTP-
// allowed via AllowHTTPHosts; with it on, exactly download.xbox.com is,
// whatever a caller-supplied Fetcher listed. (Fetcher.AllowHTTP remains
// the LAN/test seam; candidate gating in Lookup/FetchArtwork still
// applies.) The caller's Fetcher is never mutated.
func (p *XboxCDN) fetcher() *Fetcher {
	base := p.Fetcher
	if base == nil {
		base = &Fetcher{AllowedHosts: []string{"*.xboxlive.com", "*.xbox.com"}}
	}
	effective := *base
	if p.AllowLegacyHTTPArtwork {
		if !effective.AllowHTTP {
			effective.AllowHTTPHosts = []string{LegacyHTTPArtworkHost}
		}
	} else {
		effective.AllowHTTPHosts = nil
	}
	return &effective
}

// legacyHTTPBlocked reports whether an artwork URL is plain HTTP that the
// operator has not opted in to. trustedAssetURL only ever lets HTTP
// through for download.xbox.com (or loopback test seams), so any HTTP
// candidate reaching this check is legacy artwork.
func (p *XboxCDN) legacyHTTPBlocked(raw string) bool {
	if p.AllowLegacyHTTPArtwork {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "http"
}

func (p *XboxCDN) catalogBase() string {
	if p.BaseURL != "" {
		return strings.TrimSuffix(p.BaseURL, "/")
	}
	return "https://catalog.xboxlive.com"
}

// directCoverURL is the predictable box-art path, independent of the
// catalog query. With a test-seam BaseURL it points at the mock server.
func (p *XboxCDN) directCoverURL(titleID string) string {
	path := fmt.Sprintf("/content/images/66acd000-77fe-1000-9115-d802%s/%s/boxartlg.jpg",
		strings.ToLower(titleID), p.lcid())
	if p.BaseURL != "" {
		return strings.TrimSuffix(p.BaseURL, "/") + path
	}
	return "http://" + LegacyHTTPArtworkHost + path
}

// trustedAssetURL validates a catalog artwork URL: HTTPS on an allowlisted
// Xbox host, or plain HTTP only on download.xbox.com (the one host that
// has no TLS). Anything else is dropped.
func (p *XboxCDN) trustedAssetURL(raw string) string {
	raw = strings.TrimSpace(html.UnescapeString(raw))
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Hostname() == "" {
		return ""
	}
	if !p.fetcher().hostAllowed(u.Hostname()) {
		return ""
	}
	switch u.Scheme {
	case "https":
	case "http":
		// Only the TLS-less legacy asset host (and loopback mocks).
		// Whether that HTTP candidate may actually be used is the
		// AllowLegacyHTTPArtwork opt-in, checked by the callers.
		if !strings.EqualFold(u.Hostname(), LegacyHTTPArtworkHost) && !isLoopbackHost(u.Hostname()) {
			return ""
		}
	default:
		return ""
	}
	u.Fragment = ""
	return u.String()
}

const xboxCDNTestTitleID = "415608C3"

func (p *XboxCDN) Test(ctx context.Context) error {
	// Explicit operator action: bypass failure backoff so a recovered
	// catalog can be re-enabled immediately.
	_, err := p.queryCatalog(ctx, xboxCDNTestTitleID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			err = providerError(p.Name(), "catalog", KindUnavailable, "known title missing from catalog")
		}
		p.health.recordFailure(KindOf(err).String(), p.clock())
		return err
	}
	p.health.recordSuccess("")
	return nil
}

type xboxCDNFeed struct {
	XMLName    xml.Name `xml:"feed"`
	TotalItems int      `xml:"totalItems"`
	Entries    []struct {
		FullTitle   string `xml:"fullTitle"`
		Description string `xml:"description"`
		Developer   string `xml:"developer"`
		Publisher   string `xml:"publisher"`
		ReleaseDate string `xml:"releaseDate"`
		TitleID     string `xml:"titleId"`
		Images      []struct {
			FileURL          string `xml:"fileUrl"`
			RelationshipType string `xml:"relationshipType"`
		} `xml:"images>image"`
	} `xml:"entry"`
}

// queryCatalog runs the FindGames query and parses the feed. ErrNotFound
// means the catalog answered with totalItems=0 (title not in catalog);
// other errors are typed unavailable/malformed/auth.
func (p *XboxCDN) queryCatalog(ctx context.Context, titleID string) (Result, error) {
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
	headers := http.Header{}
	headers.Set("Accept", "application/atom+xml,text/xml")
	body, _, err := p.fetcher().Fetch(ctx,
		p.catalogBase()+"/Catalog/Catalog.asmx/Query?"+params.Encode(), headers, maxJSONBytes)
	if err != nil {
		return Result{}, withProvider(err, p.Name(), "catalog")
	}
	var feed xboxCDNFeed
	if xml.Unmarshal(body, &feed) != nil {
		return Result{}, providerError(p.Name(), "catalog", KindMalformed, "catalog feed is not the expected XML")
	}
	if feed.TotalItems == 0 || len(feed.Entries) == 0 {
		return Result{}, providerError(p.Name(), "catalog", KindNotFound, "")
	}
	entry := feed.Entries[0]
	if entry.TitleID != "" {
		if got := parseTitleIDValue(entry.TitleID); got != "" && got != titleID {
			return Result{}, providerError(p.Name(), "catalog", KindMalformed, "catalog returned a different title")
		}
	}
	result := Result{
		CanonicalTitle: strings.TrimSpace(entry.FullTitle),
		Description:    strings.TrimSpace(entry.Description),
		Developer:      strings.TrimSpace(entry.Developer),
		Publisher:      strings.TrimSpace(entry.Publisher),
		ProviderRef:    titleID,
	}
	if date := strings.TrimSpace(entry.ReleaseDate); len(date) >= 10 {
		result.ReleaseDate = date[:10]
	}
	// Relationship types: 33 box art (cover), 23/15 tile (icon),
	// 25 background, 27 banner. Screenshots carry no type and are
	// skipped. Large box art sorts before small.
	type asset struct {
		kind, url string
		large     bool
	}
	var assets []asset
	seen := map[string]bool{}
	for _, img := range entry.Images {
		kind := ""
		switch strings.TrimSpace(img.RelationshipType) {
		case "33":
			kind = "cover"
		case "15", "23":
			kind = "icon"
		case "25":
			kind = "background"
		case "27":
			kind = "banner"
		}
		assetURL := p.trustedAssetURL(img.FileURL)
		if kind == "" || assetURL == "" || seen[kind+"\x00"+assetURL] {
			continue
		}
		if p.legacyHTTPBlocked(assetURL) {
			// Plain-HTTP artwork without the operator opt-in: drop the
			// candidate but say so; HTTPS metadata/artwork still count.
			result.warn(WarnLegacyHTTPArtworkDisabled)
			continue
		}
		seen[kind+"\x00"+assetURL] = true
		assets = append(assets, asset{kind, assetURL, strings.Contains(assetURL, "boxartlg")})
	}
	sort.SliceStable(assets, func(a, b int) bool {
		if assets[a].kind == "cover" && assets[b].kind == "cover" {
			return assets[a].large && !assets[b].large
		}
		return false
	})
	for _, a := range assets {
		result.Artwork = append(result.Artwork,
			ArtworkCandidate{Kind: a.kind, URL: a.url, ProviderRef: titleID})
	}
	return result, nil
}

func (p *XboxCDN) Lookup(ctx context.Context, q Query) (Result, error) {
	if !validTitleID(q.TitleID) {
		return Result{}, providerError(p.Name(), "lookup", KindNotFound, "invalid title id")
	}
	titleID := strings.ToUpper(q.TitleID)
	// The direct cover candidate is independent of the catalog query:
	// it leads the artwork list and survives catalog failures. It is
	// plain HTTP in production, so without the legacy-HTTP opt-in it is
	// withheld (with a warning) and only catalog metadata/HTTPS artwork
	// can be returned.
	direct := ArtworkCandidate{Kind: "cover", URL: p.directCoverURL(titleID), ProviderRef: titleID}
	directBlocked := p.legacyHTTPBlocked(direct.URL)
	directArtwork := []ArtworkCandidate{}
	if !directBlocked {
		directArtwork = append(directArtwork, direct)
	}

	if p.health.inBackoff(p.clock()) {
		result := Result{ProviderRef: titleID, Artwork: directArtwork}
		result.warn(WarnCatalogBackoff)
		if directBlocked {
			result.warn(WarnLegacyHTTPArtworkDisabled)
		}
		return result, nil
	}
	result, err := p.queryCatalog(ctx, titleID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			// The catalog answered: this title is not in it. That is
			// missing, not unavailable, and does not trip backoff.
			p.health.recordSuccess("")
			return Result{}, err
		}
		// Unavailable/malformed/auth: keep the direct cover (when the
		// legacy-HTTP opt-in allows it), mark the result partial, and
		// back off so batch refreshes stop hammering a dead legacy
		// endpoint.
		p.health.recordFailure(KindOf(err).String(), p.clock())
		partial := Result{ProviderRef: titleID, Artwork: directArtwork}
		partial.warn(WarnCatalogFailed)
		if directBlocked {
			partial.warn(WarnLegacyHTTPArtworkDisabled)
		}
		return partial, nil
	}
	p.health.recordSuccess("")
	if directBlocked {
		result.warn(WarnLegacyHTTPArtworkDisabled)
	}
	// Direct (large) cover first, then catalog assets, deduplicated.
	merged := append([]ArtworkCandidate{}, directArtwork...)
	seen := map[string]bool{}
	if !directBlocked {
		seen[direct.Kind+"\x00"+direct.URL] = true
	}
	for _, cand := range result.Artwork {
		if seen[cand.Kind+"\x00"+cand.URL] {
			continue
		}
		seen[cand.Kind+"\x00"+cand.URL] = true
		merged = append(merged, cand)
	}
	result.Artwork = merged
	return result, nil
}

func (p *XboxCDN) FetchArtwork(ctx context.Context, c ArtworkCandidate) ([]byte, error) {
	assetURL := p.trustedAssetURL(c.URL)
	if assetURL == "" {
		return nil, providerError(p.Name(), "artwork", KindUntrusted, "artwork host is not an allowlisted Xbox host")
	}
	if p.legacyHTTPBlocked(assetURL) {
		// Explicit, typed refusal before any network contact: the
		// operator has not opted in to plain-HTTP legacy artwork.
		return nil, providerError(p.Name(), "artwork", KindDisabled, legacyHTTPArtworkDisabledDetail)
	}
	// imageHeaders carries no credentials, and Fetcher strips
	// Authorization/Cookie on plain HTTP regardless.
	body, _, err := p.fetcher().Fetch(ctx, assetURL, imageHeaders(), maxImageBytes)
	if err != nil {
		return nil, withProvider(err, p.Name(), "artwork")
	}
	return body, nil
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

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}
