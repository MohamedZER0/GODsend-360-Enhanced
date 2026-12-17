package metadata

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// testFetcher allows the loopback httptest server through the same
// validation path production traffic uses.
func testFetcher(server *httptest.Server) *Fetcher {
	u, _ := url.Parse(server.URL)
	return &Fetcher{
		AllowedHosts: []string{u.Hostname()},
		AllowPrivate: true,
		AllowHTTP:    true,
	}
}

var (
	testJPEG = []byte{0xFF, 0xD8, 0xFF, 0xE0, 0, 0, 0, 0}
	testPNG  = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n', 0, 0}
	testWebP = []byte("RIFF\x04\x00\x00\x00WEBPVP8 ")
)

// Sanitized fixtures mirroring the live XboxUnity schema verified
// 2026-12-17: rating is a string or null, filesize/author/link are
// strings, artwork URLs are plain HTTP on assets.xboxunity.net.
func xboxUnityFixtureServer(t *testing.T, titleID, name, rating string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/Resources/Lib/TitleList.php", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"Items":[{"TitleID":%q,"HBTitleID":"00000000","Name":%q,"TitleType":"360","Covers":"8"}],"Count":1}`,
			titleID, name)
	})
	mux.HandleFunc("/api/Covers/"+titleID, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `[
		 {"titleid":%q,"name":%q,"official":true,"filesize":"394287",
		  "url":"http://assets.xboxunity.net/api/boxart/3320",
		  "front":"http://assets.xboxunity.net/api/boxartfront/3320",
		  "thumbnail":"http://assets.xboxunity.net/api/boxartsm/3320",
		  "author":"29152","uploaddate":"2012-05-20 00:00:00","rating":%s,"link":"0"},
		 {"titleid":%q,"name":%q,"official":false,"filesize":"1000",
		  "url":"http://assets.xboxunity.net/api/boxart/9999",
		  "front":"https://evil.example/cover.jpg","thumbnail":"",
		  "author":"1","uploaddate":"2013-01-01 00:00:00","rating":null,"link":"0"}
		]`, titleID, name, rating, titleID, name)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func TestXboxUnityLiveSchemaFixtures(t *testing.T) {
	// The three Title IDs diagnosed live, with their real rating shapes.
	for _, tc := range []struct{ id, name, rating string }{
		{"5345080E", "Alpha Protocol", `"0"`},
		{"415608C3", "COD: Black Ops II", `"4"`},
		{"57520828", "Batman: Arkham Origins", `"5"`},
	} {
		t.Run(tc.id, func(t *testing.T) {
			server := xboxUnityFixtureServer(t, tc.id, tc.name, tc.rating)
			fetcher := testFetcher(server)
			fetcher.AllowedHosts = append(fetcher.AllowedHosts, "assets.xboxunity.net")
			provider := &XboxUnity{BaseURL: server.URL, Fetcher: fetcher}
			result, err := provider.Lookup(t.Context(), Query{TitleID: tc.id})
			if err != nil {
				t.Fatal(err)
			}
			if result.CanonicalTitle != tc.name || result.Partial {
				t.Fatalf("result = %+v", result)
			}
			// front (cover), url (cover), thumbnail (icon), then the
			// second row's url; the evil.example front is dropped and
			// trusted HTTP artwork is upgraded to HTTPS.
			if len(result.Artwork) != 4 {
				t.Fatalf("artwork = %+v", result.Artwork)
			}
			for _, cand := range result.Artwork {
				if !strings.HasPrefix(cand.URL, "https://assets.xboxunity.net/") {
					t.Fatalf("artwork not upgraded/trusted: %+v", cand)
				}
			}
			if result.Artwork[0].Kind != "cover" || !strings.Contains(result.Artwork[0].URL, "boxartfront") {
				t.Fatalf("first candidate should be the front cover: %+v", result.Artwork[0])
			}
		})
	}
}

func TestXboxUnityNumericTitleIDs(t *testing.T) {
	// Title IDs may arrive as JSON numbers or decimal strings
	// (1096157379 == 0x415608C3); both must match the queried title,
	// and another title's rows must still be dropped.
	mux := http.NewServeMux()
	mux.HandleFunc("/Resources/Lib/TitleList.php", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"Items":[{"TitleID":1096157379,"Name":"Example Game"}],"Count":1}`)
	})
	mux.HandleFunc("/api/Covers/415608C3", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[
		 {"titleid":3735928559,"front":"https://assets.xboxunity.net/wrong.jpg","official":true,"rating":9},
		 {"titleid":"1096157379","front":"https://assets.xboxunity.net/cover.jpg","official":"1","rating":"4.5"}
		]`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	fetcher := testFetcher(server)
	fetcher.AllowedHosts = append(fetcher.AllowedHosts, "assets.xboxunity.net")
	provider := &XboxUnity{BaseURL: server.URL, Fetcher: fetcher}
	result, err := provider.Lookup(t.Context(), Query{TitleID: "415608C3"})
	if err != nil {
		t.Fatal(err)
	}
	if result.CanonicalTitle != "Example Game" || len(result.Artwork) != 1 ||
		!strings.HasSuffix(result.Artwork[0].URL, "/cover.jpg") {
		t.Fatalf("result = %+v", result)
	}
}

func TestXboxUnityPartialResults(t *testing.T) {
	covers := `[{"titleid":"415608C3","name":"Example Game","official":true,"rating":"4",
		"front":"https://assets.xboxunity.net/cover.jpg"}]`
	titleList := `{"Items":[{"TitleID":"415608C3","Name":"Example Game"}],"Count":1}`
	for _, tc := range []struct {
		name        string
		titleStatus int
		coverStatus int
		coverBody   string
		wantErrKind ErrorKind
		wantWarn    string
		wantArtwork int
	}{
		{"title fails, covers kept", 500, 200, covers, "", WarnTitleLookupFailed, 1},
		{"covers fail, metadata kept", 200, 500, "", "", WarnCoversFailed, 0},
		{"covers malformed, metadata kept", 200, 200, `<html>nope</html>`, "", WarnCoversFailed, 0},
		{"both fail", 500, 503, "", KindUnavailable, "", 0},
		{"both empty", 200, 200, `[]`, KindNotFound, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/Resources/Lib/TitleList.php", func(w http.ResponseWriter, r *http.Request) {
				if tc.titleStatus != 200 {
					w.WriteHeader(tc.titleStatus)
					return
				}
				if tc.name == "both empty" {
					fmt.Fprint(w, `{"Items":[],"Count":0}`)
					return
				}
				fmt.Fprint(w, titleList)
			})
			mux.HandleFunc("/api/Covers/415608C3", func(w http.ResponseWriter, r *http.Request) {
				if tc.coverStatus != 200 {
					w.WriteHeader(tc.coverStatus)
					return
				}
				fmt.Fprint(w, tc.coverBody)
			})
			server := httptest.NewServer(mux)
			defer server.Close()
			fetcher := testFetcher(server)
			fetcher.AllowedHosts = append(fetcher.AllowedHosts, "assets.xboxunity.net")
			provider := &XboxUnity{BaseURL: server.URL, Fetcher: fetcher}
			result, err := provider.Lookup(t.Context(), Query{TitleID: "415608C3"})
			if tc.wantErrKind != "" {
				if KindOf(err) != tc.wantErrKind {
					t.Fatalf("err = %v, want kind %s", err, tc.wantErrKind)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !result.Partial || len(result.Artwork) != tc.wantArtwork {
				t.Fatalf("result = %+v", result)
			}
			found := false
			for _, warning := range result.Warnings {
				found = found || warning == tc.wantWarn
			}
			if !found {
				t.Fatalf("warnings = %v, want %s", result.Warnings, tc.wantWarn)
			}
		})
	}
}

func TestXboxUnityTestUsesKnownTitle(t *testing.T) {
	var gotPath atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath.Store(r.URL.Path)
		fmt.Fprint(w, `[{"titleid":"415608C3","front":"https://assets.xboxunity.net/c.jpg","rating":"4"}]`)
	}))
	defer server.Close()
	provider := &XboxUnity{BaseURL: server.URL, Fetcher: testFetcher(server)}
	if err := provider.Test(t.Context()); err != nil {
		t.Fatal(err)
	}
	if gotPath.Load() != "/api/Covers/415608C3" {
		t.Fatalf("test probed %v", gotPath.Load())
	}
	if provider.Health().Status != HealthOK {
		t.Fatalf("health = %+v", provider.Health())
	}
	// An empty list for a known title is unavailability, not success.
	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[]`)
	}))
	defer empty.Close()
	provider = &XboxUnity{BaseURL: empty.URL, Fetcher: testFetcher(empty)}
	if err := provider.Test(t.Context()); KindOf(err) != KindUnavailable {
		t.Fatalf("empty test err = %v", err)
	}
}

func TestProviderMalformedResponses(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html>not json</html>`)
	}))
	defer server.Close()
	provider := &XboxUnity{BaseURL: server.URL, Fetcher: testFetcher(server)}
	if _, err := provider.Lookup(t.Context(), Query{TitleID: "4E4D080B"}); !errors.Is(err, ErrMalformed) {
		t.Fatalf("err = %v", err)
	}
	romm := &RomM{BaseURL: server.URL, Fetcher: testFetcher(server)}
	if _, err := romm.Lookup(t.Context(), Query{TitleID: "4E4D080B", Name: "Example"}); !errors.Is(err, ErrMalformed) {
		t.Fatalf("romm err = %v", err)
	}
}

// ---- Xbox CDN ------------------------------------------------------------

func xboxCDNFeedFixture(titleID, name string) string {
	lower := strings.ToLower(titleID)
	img := func(rel, file string) string {
		relXML := ""
		if rel != "" {
			relXML = "<live:relationshipType>" + rel + "</live:relationshipType>"
		}
		return "<live:image>" + relXML +
			"<live:fileUrl>http://download.xbox.com/content/images/66acd000-77fe-1000-9115-d802" +
			lower + "/1033/" + file + "</live:fileUrl></live:image>"
	}
	return `<?xml version="1.0" encoding="utf-8"?>` +
		`<feed xmlns:live="http://www.live.com/marketplace" xmlns="http://www.w3.org/2005/Atom">` +
		`<live:totalItems>1</live:totalItems><live:numItems>1</live:numItems>` +
		`<title>FindGames Results</title><entry><title>` + name + `</title>` +
		`<live:fullTitle>` + name + `</live:fullTitle>` +
		`<live:description>A synthetic description.</live:description>` +
		`<live:developer>Example Dev</live:developer><live:publisher>Example Pub</live:publisher>` +
		`<live:releaseDate>2012-11-13T00:00:00</live:releaseDate>` +
		`<live:titleId>1096157379</live:titleId><live:images>` +
		img("27", "banner.png") + img("33", "boxartsm.jpg") + img("33", "boxartlg.jpg") +
		img("23", "tile.png") + img("25", "background.jpg") + img("", "screenlg1.jpg") +
		`<live:image><live:relationshipType>15</live:relationshipType>` +
		`<live:fileUrl>https://evil.example/icon.jpg</live:fileUrl></live:image>` +
		`<live:image><live:relationshipType>25</live:relationshipType>` +
		`<live:fileUrl>http://assets.xbox.com/bg.jpg</live:fileUrl></live:image>` +
		`</live:images></entry></feed>`
}

func TestXboxCDNLookupMocked(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/Catalog/Catalog.asmx/Query", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("methodName"); got != "FindGames" {
			t.Errorf("methodName = %q", got)
		}
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		fmt.Fprint(w, xboxCDNFeedFixture("415608C3", "COD: Black Ops II"))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	fetcher := testFetcher(server)
	fetcher.AllowedHosts = append(fetcher.AllowedHosts, "*.xbox.com", "*.xboxlive.com")
	// Legacy HTTP artwork opted in: direct cover plus catalog assets.
	provider := &XboxCDN{BaseURL: server.URL, Fetcher: fetcher, AllowLegacyHTTPArtwork: true}
	result, err := provider.Lookup(t.Context(), Query{TitleID: "415608C3"})
	if err != nil {
		t.Fatal(err)
	}
	if result.CanonicalTitle != "COD: Black Ops II" || result.Developer != "Example Dev" ||
		result.Publisher != "Example Pub" || result.ReleaseDate != "2012-11-13" || result.Partial {
		t.Fatalf("result = %+v", result)
	}
	kinds := map[string][]string{}
	for _, cand := range result.Artwork {
		kinds[cand.Kind] = append(kinds[cand.Kind], cand.URL)
		if strings.Contains(cand.URL, "evil.example") || strings.Contains(cand.URL, "screenlg") ||
			strings.Contains(cand.URL, "assets.xbox.com") {
			t.Fatalf("untrusted/screenshot candidate kept: %+v", cand)
		}
	}
	// Direct large cover first, then the feed's boxartlg/boxartsm
	// (in production the direct URL equals the feed's boxartlg and is
	// deduplicated; here the test seam puts it on the mock host).
	// Icon/background/banner come from relationship types.
	if len(kinds["cover"]) != 3 || !strings.HasSuffix(kinds["cover"][0], "/boxartlg.jpg") ||
		len(kinds["icon"]) != 1 || len(kinds["background"]) != 1 || len(kinds["banner"]) != 1 {
		t.Fatalf("kinds = %v", kinds)
	}
	if health := provider.Health(); health.Status != HealthOK || !health.Legacy {
		t.Fatalf("health = %+v", health)
	}
}

func TestXboxCDNPartialBackoffAndNotFound(t *testing.T) {
	var hits atomic.Int32
	mode := atomic.Value{}
	mode.Store("fail")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch mode.Load() {
		case "fail":
			w.WriteHeader(503)
		case "empty":
			fmt.Fprint(w, `<feed xmlns:live="http://www.live.com/marketplace"><live:totalItems>0</live:totalItems></feed>`)
		default:
			fmt.Fprint(w, xboxCDNFeedFixture("415608C3", "Example Game"))
		}
	}))
	defer server.Close()
	now := time.Now()
	provider := &XboxCDN{BaseURL: server.URL, Fetcher: testFetcher(server),
		AllowLegacyHTTPArtwork: true,
		now:                    func() time.Time { return now }}

	// Catalog down: direct cover still returned, marked partial.
	result, err := provider.Lookup(t.Context(), Query{TitleID: "415608C3"})
	if err != nil || !result.Partial || len(result.Artwork) != 1 ||
		!strings.HasSuffix(result.Artwork[0].URL, "/boxartlg.jpg") {
		t.Fatalf("partial result = %+v err=%v", result, err)
	}
	if provider.Health().Status != HealthUnavailable || provider.Health().RetryAfter <= 0 {
		t.Fatalf("health = %+v", provider.Health())
	}
	// Backoff: the next lookup must not hit the catalog again.
	result, err = provider.Lookup(t.Context(), Query{TitleID: "5345080E"})
	if err != nil || hits.Load() != 1 || len(result.Warnings) == 0 ||
		result.Warnings[0] != WarnCatalogBackoff {
		t.Fatalf("backoff result = %+v hits=%d err=%v", result, hits.Load(), err)
	}
	// Test bypasses backoff and clears it on success.
	mode.Store("ok")
	if err := provider.Test(t.Context()); err != nil {
		t.Fatal(err)
	}
	if provider.Health().Status != HealthOK {
		t.Fatalf("health after test = %+v", provider.Health())
	}
	// Catalog answering totalItems=0 is not_found, not unavailable.
	mode.Store("empty")
	if _, err := provider.Lookup(t.Context(), Query{TitleID: "DEADBEEF"}); KindOf(err) != KindNotFound {
		t.Fatalf("empty catalog err = %v", err)
	}
	if provider.Health().Status != HealthOK {
		t.Fatalf("not_found must not trip health: %+v", provider.Health())
	}
}

func TestXboxCDNFetchArtworkHTTPHostRestriction(t *testing.T) {
	// download.xbox.com has no TLS; with the operator opt-in on, plain
	// HTTP is allowed for that exact host only, with credentials
	// stripped and public-IP pinning intact.
	var hits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/content/images/x/1033/boxartlg.jpg", func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Errorf("credentials sent to plain-HTTP legacy host")
		}
		_, _ = w.Write(testJPEG)
	})
	mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		// Redirect revalidation must refuse plain HTTP to another host.
		http.Redirect(w, r, "http://assets.xbox.com/bg.jpg", http.StatusFound)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	serverURL, _ := url.Parse(server.URL)
	fetcher := &Fetcher{
		AllowedHosts: []string{"*.xbox.com", "*.xboxlive.com"},
		// Even a broader caller-supplied list is narrowed to the exact
		// legacy host by the provider.
		AllowHTTPHosts: []string{"download.xbox.com", "assets.xbox.com"},
		LookupIP: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("203.0.113.10")}, nil
		},
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, serverURL.Host)
		},
	}
	provider := &XboxCDN{Fetcher: fetcher, AllowLegacyHTTPArtwork: true}
	if got := provider.fetcher().AllowHTTPHosts; len(got) != 1 || got[0] != LegacyHTTPArtworkHost {
		t.Fatalf("effective AllowHTTPHosts = %v, want exact legacy host only", got)
	}
	body, err := provider.FetchArtwork(t.Context(), ArtworkCandidate{
		Kind: "cover", URL: "http://download.xbox.com/content/images/x/1033/boxartlg.jpg"})
	if err != nil || len(body) == 0 {
		t.Fatalf("fetch = %v %v", body, err)
	}
	// Credentials attached by a caller are stripped before plain HTTP.
	headers := http.Header{}
	headers.Set("Authorization", "Bearer synthetic")
	headers.Set("Cookie", "session=synthetic")
	if _, _, err := provider.fetcher().Fetch(t.Context(),
		"http://download.xbox.com/content/images/x/1033/boxartlg.jpg", headers, maxImageBytes); err != nil {
		t.Fatalf("fetch with credentials attached = %v", err)
	}
	// A redirect from the legacy host to plain HTTP elsewhere is refused
	// at revalidation, before any second request is dialed.
	before := hits.Load()
	if _, err := provider.FetchArtwork(t.Context(), ArtworkCandidate{
		Kind: "cover", URL: "http://download.xbox.com/redirect"}); KindOf(err) != KindUntrusted {
		t.Errorf("redirect fetch err = %v, want untrusted", err)
	}
	if hits.Load() != before+1 {
		t.Errorf("redirect target was contacted: hits %d -> %d", before, hits.Load())
	}
	// HTTP on any other Xbox host, non-Xbox hosts, and the legacy host
	// on a non-default port are refused.
	for _, raw := range []string{
		"http://assets.xbox.com/bg.jpg",
		"http://catalog.xboxlive.com/Catalog/Product/CoverArt/415608C3/en-US/1",
		"http://download.xbox.com:8080/content/images/x/1033/boxartlg.jpg",
		"https://evil.example/cover.jpg",
	} {
		if _, err := provider.FetchArtwork(t.Context(), ArtworkCandidate{Kind: "cover", URL: raw}); KindOf(err) != KindUntrusted {
			t.Errorf("FetchArtwork(%s) err = %v, want untrusted", raw, err)
		}
	}
}

func TestXboxCDNLegacyHTTPArtworkDisabledByDefault(t *testing.T) {
	// Zero value: opt-in off. The default fetcher must not HTTP-allow
	// any host, and health must say artwork is not fetched.
	provider := &XboxCDN{}
	if provider.AllowLegacyHTTPArtwork {
		t.Fatal("legacy HTTP artwork must default off")
	}
	if got := provider.fetcher().AllowHTTPHosts; len(got) != 0 {
		t.Fatalf("default AllowHTTPHosts = %v, want none", got)
	}
	if detail := provider.Health().Detail; !strings.Contains(detail, "legacy HTTP artwork disabled") {
		t.Fatalf("health detail = %q", detail)
	}
	enabled := &XboxCDN{AllowLegacyHTTPArtwork: true}
	if got := enabled.fetcher().AllowHTTPHosts; len(got) != 1 || got[0] != LegacyHTTPArtworkHost {
		t.Fatalf("enabled AllowHTTPHosts = %v", got)
	}
	if detail := enabled.Health().Detail; !strings.Contains(detail, "legacy HTTP artwork enabled for download.xbox.com only") {
		t.Fatalf("enabled health detail = %q", detail)
	}

	// Blocked direct cover: typed KindDisabled error naming the setting,
	// and no network contact even if the injected fetcher would allow it.
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write(testJPEG)
	}))
	defer server.Close()
	serverURL, _ := url.Parse(server.URL)
	fetcher := &Fetcher{
		AllowedHosts:   []string{"*.xbox.com", "*.xboxlive.com"},
		AllowHTTPHosts: []string{"download.xbox.com"},
		LookupIP: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("203.0.113.10")}, nil
		},
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, serverURL.Host)
		},
	}
	blocked := &XboxCDN{Fetcher: fetcher}
	if got := blocked.fetcher().AllowHTTPHosts; len(got) != 0 {
		t.Fatalf("disabled AllowHTTPHosts = %v, want stripped", got)
	}
	_, err := blocked.FetchArtwork(t.Context(), ArtworkCandidate{
		Kind: "cover", URL: "http://download.xbox.com/content/images/x/1033/boxartlg.jpg"})
	if KindOf(err) != KindDisabled || !errors.Is(err, ErrDisabled) {
		t.Fatalf("blocked fetch err = %v, want typed disabled", err)
	}
	if !strings.Contains(err.Error(), "Allow legacy HTTP artwork") {
		t.Fatalf("blocked fetch error must name the setting: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("blocked fetch contacted the network %d times", hits.Load())
	}
	// Wrong-host HTTP stays untrusted, not "disabled".
	if _, err := blocked.FetchArtwork(t.Context(), ArtworkCandidate{
		Kind: "cover", URL: "http://assets.xbox.com/bg.jpg"}); KindOf(err) != KindUntrusted {
		t.Errorf("wrong-host fetch err = %v, want untrusted", err)
	}
}

func TestXboxCDNLookupLegacyHTTPArtworkDisabled(t *testing.T) {
	// Catalog metadata (HTTPS in production; loopback mock here) still
	// flows with the opt-in off; HTTP artwork candidates and the direct
	// cover are dropped with an explicit warning, HTTPS artwork is kept.
	feed := strings.Replace(xboxCDNFeedFixture("415608C3", "Example Game"), "</live:images>",
		`<live:image><live:relationshipType>25</live:relationshipType>`+
			`<live:fileUrl>https://images.xbox.com/bg-https.jpg</live:fileUrl></live:image></live:images>`, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/Catalog/Catalog.asmx/Query", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		fmt.Fprint(w, feed)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	fetcher := testFetcher(server)
	fetcher.AllowedHosts = append(fetcher.AllowedHosts, "*.xbox.com", "*.xboxlive.com")
	provider := &XboxCDN{BaseURL: server.URL, Fetcher: fetcher}
	result, err := provider.Lookup(t.Context(), Query{TitleID: "415608C3"})
	if err != nil {
		t.Fatal(err)
	}
	if result.CanonicalTitle != "Example Game" || !result.Partial {
		t.Fatalf("result = %+v", result)
	}
	if len(result.Artwork) != 1 || result.Artwork[0].URL != "https://images.xbox.com/bg-https.jpg" {
		t.Fatalf("artwork = %+v, want only the HTTPS candidate", result.Artwork)
	}
	found := false
	for _, warning := range result.Warnings {
		found = found || warning == WarnLegacyHTTPArtworkDisabled
	}
	if !found {
		t.Fatalf("warnings = %v, want %s", result.Warnings, WarnLegacyHTTPArtworkDisabled)
	}
	// Connection test is catalog-only and must not fail for the opt-in.
	if err := provider.Test(t.Context()); err != nil {
		t.Fatalf("test with legacy HTTP disabled = %v", err)
	}

	// Catalog down + opt-in off: partial result with no artwork and both
	// warnings, never a silent empty success.
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(503)
	}))
	defer down.Close()
	provider = &XboxCDN{BaseURL: down.URL, Fetcher: testFetcher(down)}
	result, err = provider.Lookup(t.Context(), Query{TitleID: "415608C3"})
	if err != nil || !result.Partial || len(result.Artwork) != 0 {
		t.Fatalf("catalog-down result = %+v err=%v", result, err)
	}
	joined := strings.Join(result.Warnings, ",")
	if !strings.Contains(joined, WarnCatalogFailed) ||
		!strings.Contains(joined, WarnLegacyHTTPArtworkDisabled) {
		t.Fatalf("warnings = %v", result.Warnings)
	}
}

// ---- RomM ----------------------------------------------------------------

func rommPlatformsFixture() string {
	return `[
	 {"id":6,"slug":"xbox","fs_slug":"xbox","name":"Xbox","igdb_id":11},
	 {"id":7,"slug":"xbox360","fs_slug":"xbox360","name":"Xbox 360","igdb_id":12}
	]`
}

func TestRomMLookupAuthAndMatching(t *testing.T) {
	var server *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/api/platforms", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, rommPlatformsFixture())
	})
	mux.HandleFunc("/api/roms", func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "operator" || pass != "s3cret-value" {
			t.Errorf("basic auth missing or wrong")
			w.WriteHeader(401)
			return
		}
		if strings.Contains(r.URL.String(), "s3cret") {
			t.Errorf("secret leaked into URL")
		}
		if got := r.URL.Query().Get("platform_ids"); got != "7" {
			t.Errorf("platform_ids = %q, want Xbox 360 platform 7", got)
		}
		fmt.Fprintf(w, `{"items":[
		 {"id":1,"name":"Example Game","platform_id":6,"platform_slug":"xbox",
		  "path_cover_large":"/assets/romm/resources/roms/6/1/cover/big.png"},
		 {"id":2,"name":"Example Game","summary":"A synthetic summary.","platform_id":7,
		  "platform_slug":"xbox360",
		  "path_cover_large":"/assets/romm/resources/roms/7/2/cover/big.png?ts=2026-01-10 22:28:27",
		  "path_cover_small":"/assets/romm/resources/roms/7/2/cover/small.png",
		  "url_cover":"https://evil.example/cover.jpg",
		  "metadatum":{"companies":["Example Pub"],"first_release_date":1352764800000}}
		],"total":2}`)
	})
	server = httptest.NewServer(mux)
	defer server.Close()
	provider := &RomM{BaseURL: server.URL, Username: "operator", Secret: "s3cret-value", Fetcher: testFetcher(server)}
	result, err := provider.Lookup(t.Context(), Query{TitleID: "415608C3", Name: "Example Game"})
	if err != nil {
		t.Fatal(err)
	}
	// The Xbox (original) platform row must be filtered out even though
	// the name matches exactly.
	if result.ProviderRef != "2" || result.Publisher != "Example Pub" ||
		result.ReleaseDate != "2012-11-13" || result.Partial || len(result.Artwork) != 2 {
		t.Fatalf("result = %+v", result)
	}
	for _, cand := range result.Artwork {
		if !strings.HasPrefix(cand.URL, server.URL+"/assets/") || strings.Contains(cand.URL, " ") {
			t.Fatalf("artwork not resolved/escaped: %+v", cand)
		}
	}
	if err := provider.Test(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestRomMSubpathBaseAndRelativeCovers(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/romm/api/platforms", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, rommPlatformsFixture())
	})
	mux.HandleFunc("/romm/api/roms", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"items":[{"id":2,"name":"Example Game","platform_id":7,
		 "path_cover_large":"/assets/romm/resources/roms/7/2/cover/big.png",
		 "path_cover_small":"assets/romm/resources/roms/7/2/cover/small.png"}]}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	provider := &RomM{BaseURL: server.URL + "/romm", Fetcher: testFetcher(server)}
	result, err := provider.Lookup(t.Context(), Query{Name: "Example Game"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Artwork) != 2 ||
		!strings.HasPrefix(result.Artwork[0].URL, server.URL+"/romm/assets/") {
		t.Fatalf("artwork = %+v", result.Artwork)
	}
}

func TestRomMMetadataOnlyIsPartial(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/platforms", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, rommPlatformsFixture())
	})
	mux.HandleFunc("/api/roms", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"items":[{"id":2,"name":"Example Game","summary":"Synthetic.",
		 "platform_id":7,"path_cover_large":null,"path_cover_small":"",
		 "url_cover":"https://images.example/cover.jpg"}]}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	// External cover present but opt-in off: partial, with warnings.
	provider := &RomM{BaseURL: server.URL, Fetcher: testFetcher(server)}
	result, err := provider.Lookup(t.Context(), Query{Name: "Example Game"})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Partial || len(result.Artwork) != 0 || !result.HasMetadata() {
		t.Fatalf("metadata-only result = %+v", result)
	}
	joined := strings.Join(result.Warnings, ",")
	if !strings.Contains(joined, WarnNoArtwork) || !strings.Contains(joined, WarnExternalSkipped) {
		t.Fatalf("warnings = %v", result.Warnings)
	}

	// Opt-in on: external candidate is produced and marked.
	provider.AllowExternalArtwork = true
	result, err = provider.Lookup(t.Context(), Query{Name: "Example Game"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Artwork) != 1 || !result.Artwork[0].External ||
		result.Artwork[0].URL != "https://images.example/cover.jpg" {
		t.Fatalf("external artwork = %+v", result.Artwork)
	}
	// ...but fetching it still requires the opt-in at fetch time.
	provider.AllowExternalArtwork = false
	if _, err := provider.FetchArtwork(t.Context(), result.Artwork[0]); KindOf(err) != KindUntrusted {
		t.Fatalf("external fetch without opt-in err = %v", err)
	}
}

func TestRomMPlatformMissingAndAmbiguous(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/platforms", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"id":6,"slug":"xbox","fs_slug":"xbox","name":"Xbox","igdb_id":11}]`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	provider := &RomM{BaseURL: server.URL, Fetcher: testFetcher(server)}
	if err := provider.Test(t.Context()); KindOf(err) != KindNotFound {
		t.Fatalf("missing platform test err = %v", err)
	}
	if _, err := provider.Lookup(t.Context(), Query{Name: "Example"}); KindOf(err) != KindNotFound {
		t.Fatalf("missing platform lookup err = %v", err)
	}
}

func TestRomMFetchArtworkWebPAndLoginPage(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/assets/cover.webp", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(testWebP)
	})
	mux.HandleFunc("/assets/cover.png", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			t.Errorf("local artwork fetch must carry RomM credentials")
		}
		_, _ = w.Write(testPNG)
	})
	mux.HandleFunc("/assets/only.webp", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(testWebP)
	})
	mux.HandleFunc("/assets/login.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html>login</html>`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	provider := &RomM{BaseURL: server.URL, Username: "operator", Secret: "s3cret", Fetcher: testFetcher(server)}

	body, err := provider.FetchArtwork(t.Context(),
		ArtworkCandidate{Kind: "cover", URL: server.URL + "/assets/cover.webp"})
	if err != nil || string(body) != string(testPNG) {
		t.Fatalf("webp sibling fetch = %v %v", body, err)
	}
	if _, err := provider.FetchArtwork(t.Context(),
		ArtworkCandidate{Kind: "cover", URL: server.URL + "/assets/only.webp"}); KindOf(err) != KindUnsupportedMedia {
		t.Fatalf("webp-only err = %v", err)
	}
	if _, err := provider.FetchArtwork(t.Context(),
		ArtworkCandidate{Kind: "cover", URL: server.URL + "/assets/login.png"}); KindOf(err) != KindAuth {
		t.Fatalf("login page err = %v", err)
	}
	// Off-host artwork is refused before any credential could be sent.
	if _, err := provider.FetchArtwork(t.Context(),
		ArtworkCandidate{Kind: "cover", URL: "https://evil.example/cover.jpg"}); KindOf(err) != KindUntrusted {
		t.Fatalf("off-host err = %v", err)
	}
}

// ---- Fetcher -------------------------------------------------------------

func TestFetcherStatusErrorKinds(t *testing.T) {
	for _, tc := range []struct {
		status int
		kind   ErrorKind
	}{
		{401, KindAuth}, {403, KindAuth}, {404, KindNotFound},
		{429, KindUnavailable}, {500, KindUnavailable}, {503, KindUnavailable},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tc.status == 429 {
				w.Header().Set("Retry-After", "120")
			}
			w.WriteHeader(tc.status)
		}))
		_, _, err := testFetcher(server).Fetch(t.Context(), server.URL, nil, 1024)
		server.Close()
		if KindOf(err) != tc.kind {
			t.Errorf("status %d kind = %s (%v)", tc.status, KindOf(err), err)
		}
		var pe *ProviderError
		if errors.As(err, &pe) && tc.status == 429 && pe.RetryAfter != 2*time.Minute {
			t.Errorf("retry-after = %v", pe.RetryAfter)
		}
	}
}

func TestFetcherDestinationRestrictions(t *testing.T) {
	ctx := t.Context()
	public := &Fetcher{AllowedHosts: []string{"xboxunity.net", "*.xboxunity.net"}}
	for _, raw := range []string{
		"http://xboxunity.net/api/Covers/4E4D080B",     // plain HTTP
		"https://evil.example/cover.jpg",               // host not allowlisted
		"https://xboxunity.net.evil.example/cover.jpg", // suffix trick
		"https://user:pass@xboxunity.net/cover.jpg",    // userinfo
		"https://xboxunity.net:8443/cover.jpg",         // non-default port
		"https://169.254.169.254/latest/meta-data/",    // cloud metadata
	} {
		if _, _, err := public.Fetch(ctx, raw, nil, 1024); !errors.Is(err, ErrUntrusted) {
			t.Errorf("Fetch(%s) err = %v, want untrusted", raw, err)
		}
	}
	// DNS rebinding: allowlisted name resolving to a private address.
	rebinding := &Fetcher{
		AllowedHosts: []string{"xboxunity.net"},
		LookupIP: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("192.168.1.10")}, nil
		},
	}
	if _, _, err := rebinding.Fetch(ctx, "https://xboxunity.net/x", nil, 1024); !errors.Is(err, ErrUntrusted) {
		t.Errorf("rebinding err = %v", err)
	}
	// LAN provider may use private addresses but never link-local metadata.
	lan := &Fetcher{AllowedHosts: []string{"169.254.169.254"}, AllowPrivate: true, AllowHTTP: true}
	if _, _, err := lan.Fetch(ctx, "http://169.254.169.254/latest/meta-data/", nil, 1024); !errors.Is(err, ErrUntrusted) {
		t.Errorf("metadata err = %v", err)
	}
}

func TestFetcherRedirectPolicy(t *testing.T) {
	var server *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/start", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://evil.example/steal", http.StatusFound)
	})
	mux.HandleFunc("/loop", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/loop", http.StatusFound)
	})
	mux.HandleFunc("/ok", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "done")
	})
	mux.HandleFunc("/to-ok", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/ok", http.StatusFound)
	})
	server = httptest.NewServer(mux)
	defer server.Close()
	fetcher := testFetcher(server)
	if _, _, err := fetcher.Fetch(t.Context(), server.URL+"/start", nil, 1024); !errors.Is(err, ErrUntrusted) {
		t.Errorf("cross-host redirect err = %v", err)
	}
	if _, _, err := fetcher.Fetch(t.Context(), server.URL+"/loop", nil, 1024); !errors.Is(err, ErrUntrusted) {
		t.Errorf("redirect loop err = %v", err)
	}
	body, _, err := fetcher.Fetch(t.Context(), server.URL+"/to-ok", nil, 1024)
	if err != nil || string(body) != "done" {
		t.Errorf("same-host redirect: %q %v", body, err)
	}
	// Oversized responses are rejected.
	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, strings.Repeat("x", 4096))
	}))
	defer big.Close()
	if _, _, err := testFetcher(big).Fetch(t.Context(), big.URL, nil, 1024); !errors.Is(err, ErrMalformed) {
		t.Errorf("oversized err = %v", err)
	}
}
