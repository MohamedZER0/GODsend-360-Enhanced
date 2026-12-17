package metadata

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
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

func TestXboxUnityLookupMocked(t *testing.T) {
	var server *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/Resources/Lib/TitleList.php", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("search") != "4E4D080B" {
			t.Errorf("search = %q", r.URL.Query().Get("search"))
		}
		fmt.Fprint(w, `{"Items":[{"Name":"Example Game","TitleID":"4E4D080B"}]}`)
	})
	mux.HandleFunc("/api/Covers/4E4D080B", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `[
		 {"titleid":"DEADBEEF","front":"%s/wrong.jpg","official":true,"rating":9},
		 {"titleid":"4E4D080B","front":"https://evil.example/cover.jpg","official":true,"rating":8},
		 {"titleid":"4E4D080B","front":"%s/cover.jpg","thumbnail":"%s/thumb.jpg","official":true,"rating":5}
		]`, server.URL, server.URL, server.URL)
	})
	server = httptest.NewServer(mux)
	defer server.Close()
	provider := &XboxUnity{BaseURL: server.URL, Fetcher: testFetcher(server)}
	result, err := provider.Lookup(t.Context(), Query{TitleID: "4E4D080B"})
	if err != nil {
		t.Fatal(err)
	}
	if result.CanonicalTitle != "Example Game" {
		t.Fatalf("canonical = %q", result.CanonicalTitle)
	}
	// Wrong-title and third-party-host artwork must be dropped.
	if len(result.Artwork) != 2 {
		t.Fatalf("artwork = %+v", result.Artwork)
	}
	for _, cand := range result.Artwork {
		if strings.Contains(cand.URL, "evil.example") || strings.Contains(cand.URL, "wrong") {
			t.Fatalf("untrusted candidate kept: %+v", cand)
		}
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

func TestRomMLookupAuthAndMatching(t *testing.T) {
	var server *httptest.Server
	mux := http.NewServeMux()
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
		fmt.Fprintf(w, `{"items":[
		 {"id":1,"name":"Other Game","path_cover_large":"/assets/other.jpg"},
		 {"id":2,"name":"Example Game","summary":"A synthetic summary.",
		  "path_cover_large":"/assets/cover.jpg","path_cover_small":"/assets/small.jpg",
		  "url_cover":"https://evil.example/cover.jpg"}
		]}`)
	})
	mux.HandleFunc("/api/platforms", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[]`)
	})
	server = httptest.NewServer(mux)
	defer server.Close()
	provider := &RomM{BaseURL: server.URL, Username: "operator", Secret: "s3cret-value", Fetcher: testFetcher(server)}
	result, err := provider.Lookup(t.Context(), Query{TitleID: "4E4D080B", Name: "Example Game"})
	if err != nil {
		t.Fatal(err)
	}
	if result.CanonicalTitle != "Example Game" || result.ProviderRef != "2" || len(result.Artwork) != 2 {
		t.Fatalf("result = %+v", result)
	}
	for _, cand := range result.Artwork {
		if !strings.HasPrefix(cand.URL, server.URL) {
			t.Fatalf("artwork left configured host: %+v", cand)
		}
	}
	if err := provider.Test(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestXboxCDNLookupMocked(t *testing.T) {
	var server *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/Catalog/Catalog.asmx/Query", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<feed>
		 <live:image><live:fileUrl>%s/bg.jpg</live:fileUrl><live:relationshipType>25</live:relationshipType></live:image>
		 <live:image><live:fileUrl>https://evil.example/icon.jpg</live:fileUrl><live:relationshipType>15</live:relationshipType></live:image>
		 <live:image><live:fileUrl>%s/banner.jpg</live:fileUrl><live:relationshipType>27</live:relationshipType></live:image>
		</feed>`, server.URL, server.URL)
	})
	server = httptest.NewServer(mux)
	defer server.Close()
	provider := &XboxCDN{BaseURL: server.URL, Fetcher: testFetcher(server)}
	result, err := provider.Lookup(t.Context(), Query{TitleID: "4E4D080B"})
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]bool{}
	for _, cand := range result.Artwork {
		kinds[cand.Kind] = true
		if strings.Contains(cand.URL, "evil.example") {
			t.Fatalf("untrusted candidate kept: %+v", cand)
		}
	}
	if !kinds["cover"] || !kinds["background"] || !kinds["banner"] || kinds["icon"] {
		t.Fatalf("kinds = %v (%+v)", kinds, result.Artwork)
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
		if r.Header.Get("Authorization") != "" {
			t.Errorf("authorization forwarded across redirect host change check")
		}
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
