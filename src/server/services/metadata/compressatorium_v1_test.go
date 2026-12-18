package metadata

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func compressatoriumToolsServer(t *testing.T, tools string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"status":"ok","version":"4.6.0"}`))
		case "/api/version":
			_, _ = w.Write([]byte(`{"version":"4.6.0"}`))
		case "/api/tools":
			_, _ = w.Write([]byte(tools))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestCompressatoriumRomConvertoParser(t *testing.T) {
	// Upstream v4.6.0 shape: tool plugin ids, ZAR = rom_converto.
	server := compressatoriumToolsServer(t,
		`{"available":["xiso","rom_converto"],"unavailable":["chd"]}`)
	status, err := (&Compressatorium{BaseURL: server.URL, Token: "tok"}).Test(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if status.Version != "4.6.0" || len(status.Capabilities) != 2 {
		t.Fatalf("status: %+v", status)
	}
	byRoute := map[string]CompressatoriumCapability{}
	for _, d := range status.Details {
		byRoute[d.Route] = d
	}
	if zar := byRoute["iso-to-zar"]; !zar.Available || zar.Tool != "rom_converto" || zar.Mode != "zar_compress" {
		t.Fatalf("zar detail: %+v", zar)
	}
	if xiso := byRoute["iso-to-xiso-external"]; !xiso.Available || xiso.Tool != "xiso" || xiso.Mode != "xiso_rewrite" {
		t.Fatalf("xiso detail: %+v", xiso)
	}

	// Object entries with id+mode.
	server = compressatoriumToolsServer(t,
		`{"available":[{"id":"rom_converto","mode":"zar_compress"},{"id":"xiso","mode":"xiso_rewrite"}],"unavailable":[]}`)
	status, err = (&Compressatorium{BaseURL: server.URL}).Test(t.Context())
	if err != nil || len(status.Capabilities) != 2 {
		t.Fatalf("object tools: %+v %v", status, err)
	}
}

func TestCompressatoriumUnavailableAndAbsentTools(t *testing.T) {
	server := compressatoriumToolsServer(t,
		`{"available":["xiso"],"unavailable":["rom_converto"]}`)
	status, err := (&Compressatorium{BaseURL: server.URL}).Test(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range status.Details {
		if d.Route == "iso-to-zar" {
			if d.Available || d.ReasonKind != "missing_binary" ||
				!strings.Contains(d.Reason, "missing binary or prerequisites") {
				t.Fatalf("unavailable zar detail: %+v", d)
			}
		}
	}
	if len(status.Capabilities) != 1 || status.Capabilities[0] != "iso-to-xiso-external" {
		t.Fatalf("capabilities: %v", status.Capabilities)
	}

	// Pre-4.6 server: rom_converto absent entirely.
	server = compressatoriumToolsServer(t, `{"available":["xiso"],"unavailable":[]}`)
	status, err = (&Compressatorium{BaseURL: server.URL}).Test(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range status.Details {
		if d.Route == "iso-to-zar" && (d.Available || d.ReasonKind != "unsupported_version") {
			t.Fatalf("absent zar detail: %+v", d)
		}
	}
}

func TestCompressatoriumAuthDetails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	status, err := (&Compressatorium{BaseURL: server.URL, Token: "wrong"}).Test(t.Context())
	if KindOf(err) != KindAuth {
		t.Fatalf("err: %v", err)
	}
	if len(status.Details) != 2 {
		t.Fatalf("details: %+v", status.Details)
	}
	for _, d := range status.Details {
		if d.Available || d.ReasonKind != "invalid_credentials" {
			t.Fatalf("auth detail: %+v", d)
		}
	}
	// Unreachable -> provider_unavailable details.
	status, err = (&Compressatorium{BaseURL: "http://127.0.0.1:1"}).Test(context.Background())
	if err == nil {
		t.Fatal("unreachable accepted")
	}
	for _, d := range status.Details {
		if d.ReasonKind != "provider_unavailable" {
			t.Fatalf("unreachable detail: %+v", d)
		}
	}
}

func TestISOArchiveDiscoverAndFetchMock(t *testing.T) {
	iso := []byte("synthetic iso bytes")
	sha := fmt.Sprintf("%x", sha256.Sum256(iso))
	var sawAuth bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			sawAuth = true
		}
		switch {
		case r.URL.Path == "/metadata/allowed-item":
			_, _ = fmt.Fprintf(w, `{"metadata":{},"files":[
			 {"name":"4E4D080B/0ABC1234/Game (USA) Disc 1.iso","size":"%d","sha256":"%s"},
			 {"name":"private.iso","size":"10","private":"true"},
			 {"name":"notes.txt","size":"3"}]}`, len(iso), sha)
		case r.URL.Path == "/metadata/restricted-item":
			_, _ = w.Write([]byte(`{"metadata":{"access-restricted-item":"true"},"files":[{"name":"x.iso","size":"10"}]}`))
		case strings.HasPrefix(r.URL.Path, "/download/allowed-item/"):
			_, _ = w.Write(iso)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := &ISOArchive{
		Items: []string{"allowed-item", "restricted-item"}, BaseURL: server.URL,
		Fetcher: &Fetcher{AllowedHosts: []string{"127.0.0.1"}, AllowPrivate: true, AllowHTTP: true},
	}
	candidates, err := client.ListISOCandidates(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 1 {
		t.Fatalf("candidates: %+v", candidates)
	}
	cand := candidates[0]
	if cand.TitleID != "4E4D080B" || cand.MediaID != "0ABC1234" || cand.Disc != 1 ||
		cand.Region != "USA" || cand.SHA256 != sha || !cand.TrustedHash || cand.Size != int64(len(iso)) {
		t.Fatalf("candidate: %+v", cand)
	}
	var buf strings.Builder
	result, err := client.FetchISO(t.Context(), cand.Ref, 1<<20, &buf, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Bytes != int64(len(iso)) || result.SHA256 != sha || buf.String() != string(iso) {
		t.Fatalf("fetch: %+v %q", result, buf.String())
	}
	if sawAuth {
		t.Fatal("credentials sent to archive")
	}
	// Non-allowlisted item is refused.
	if _, err := client.FetchISO(t.Context(), "other-item/x.iso", 1<<20, &buf, nil); err == nil {
		t.Fatal("non-allowlisted fetch accepted")
	}
}
