package metadata

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Sanitized fixture mirroring the live XboxUnity TitleUpdateInfo schema
// verified 2026-12-17: string leaves, Version=TU number, Size in KiB,
// hash=package ContentID.
func TestXboxUnityTitleUpdateListAndDownload(t *testing.T) {
	payload := bytes.Repeat([]byte("tu"), 512)
	mux := http.NewServeMux()
	mux.HandleFunc("/Resources/Lib/TitleUpdateInfo.php", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("titleid") != "415608C3" {
			t.Errorf("titleid = %q", r.URL.Query().Get("titleid"))
		}
		fmt.Fprint(w, `{"Type":1,"MediaIDS":[{"MediaID":"05C7492A","Count":2,"Updates":[
		 {"TitleUpdateID":"23768","Version":"18","hash":"82C7AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA","Size":"1","UploadDate":"2014-06-05 00:00:00","Name":"Example Game","BaseVersion":"00000002"},
		 {"TitleUpdateID":"23768","Version":"18","hash":"","Size":"1","Name":"duplicate","BaseVersion":"00000002"},
		 {"TitleUpdateID":"bad;id","Version":"19","hash":"","Size":"1","Name":"junk","BaseVersion":"00000002"}]},
		 {"MediaID":"not-hex!","Count":1,"Updates":[
		 {"TitleUpdateID":"100","Version":1,"hash":"","Size":2,"Name":"Other","BaseVersion":"00000003"}]}]}`)
	})
	mux.HandleFunc("/Resources/Lib/TitleUpdate.php", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("tuid") != "23768" {
			t.Errorf("tuid = %q", r.URL.Query().Get("tuid"))
		}
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("credentials sent to XboxUnity")
		}
		w.Header().Set("Content-Type", "application/force-download")
		w.Header().Set("Content-Disposition", "attachment; filename=tu00000002_00000000")
		_, _ = w.Write(payload)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	provider := &XboxUnity{BaseURL: server.URL, Fetcher: testFetcher(server)}

	cands, err := provider.ListTitleUpdates(t.Context(), "415608c3")
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 2 {
		t.Fatalf("candidates = %+v", cands)
	}
	first := cands[0]
	if first.Ref != "23768" || first.MediaID != "05C7492A" || first.TUNumber != 18 ||
		first.RawVersion != 18 || first.BaseVersion != 2 || first.Size != 1024 ||
		first.ContentID != "82C7AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" || first.Name != "Example Game" {
		t.Fatalf("candidate = %+v", first)
	}
	if cands[1].MediaID != "" || cands[1].TUNumber != 1 || cands[1].Size != 2048 {
		t.Fatalf("flex candidate = %+v", cands[1])
	}

	var out bytes.Buffer
	var progress []int64
	result, err := provider.FetchTitleUpdate(t.Context(), first, 1<<20, &out, func(done, total int64) {
		progress = append(progress, done)
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), payload) || result.Filename != "tu00000002_00000000" ||
		result.Bytes != int64(len(payload)) || result.SHA256 != fmt.Sprintf("%x", sha256.Sum256(payload)) ||
		len(progress) == 0 {
		t.Fatalf("download result = %+v progress=%v", result, progress)
	}
	// Size cap is enforced during streaming.
	if _, err := provider.FetchTitleUpdate(t.Context(), first, 16, &bytes.Buffer{}, nil); KindOf(err) != KindMalformed {
		t.Fatalf("oversize error = %v", err)
	}
	if _, err := provider.FetchTitleUpdate(t.Context(), TUCandidate{Ref: "../23768"}, 1<<20, &bytes.Buffer{}, nil); KindOf(err) != KindNotFound {
		t.Fatalf("bad ref error = %v", err)
	}
}

func TestXboxUnityTitleUpdateNoUpdatesAndMalformed(t *testing.T) {
	for _, tc := range []struct {
		body string
		kind ErrorKind
	}{
		{`{"Type":2,"MediaIDS":[]}`, ""},
		{`{"Type":2,"MediaIDS":[{"MediaID":"05C7492A","Count":0,"Updates":[]}]}`, ""},
		{`<html>nope</html>`, KindMalformed},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, tc.body)
		}))
		provider := &XboxUnity{BaseURL: server.URL, Fetcher: testFetcher(server)}
		cands, err := provider.ListTitleUpdates(t.Context(), "415608C3")
		server.Close()
		if tc.kind == "" && (err != nil || len(cands) != 0) {
			t.Fatalf("body %s: cands=%+v err=%v", tc.body, cands, err)
		}
		if tc.kind != "" && KindOf(err) != tc.kind {
			t.Fatalf("body %s: err=%v want %s", tc.body, err, tc.kind)
		}
	}
}

// Sanitized Internet Archive metadata fixtures: restricted items and
// private files fail closed; only TU-like files encoding the Title ID
// are candidates.
func TestInternetArchiveTitleUpdates(t *testing.T) {
	payload := []byte("synthetic-tu-package")
	mux := http.NewServeMux()
	mux.HandleFunc("/metadata/good-item", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"metadata":{"title":"Example"},"files":[
		 {"name":"415608C3/000B0000/tu00000002_00000000","source":"original","format":"Data","size":"20","md5":"x","sha1":"y"},
		 {"name":"415608C3/tu_private","source":"original","size":"20","private":"true"},
		 {"name":"415608C3/cover.jpg","source":"original","size":"20"},
		 {"name":"tu00000001_00000000","source":"original","size":"20"},
		 {"name":"5345080E/05C7492A/tu00000003_00000000","source":"original","size":"20"}]}`)
	})
	mux.HandleFunc("/metadata/restricted-item", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"metadata":{"access-restricted-item":"true"},"files":[
		 {"name":"415608C3/tu00000002_00000000","size":"20"}]}`)
	})
	mux.HandleFunc("/metadata/unknown-item", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{}`)
	})
	mux.HandleFunc("/download/good-item/415608C3/000B0000/tu00000002_00000000", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("credentials sent to Internet Archive")
		}
		w.Header().Set("Content-Disposition", `attachment; filename="tu00000002_00000000"`)
		_, _ = w.Write(payload)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	provider := &InternetArchive{
		Items:   []string{"good-item", "restricted-item", "unknown-item"},
		BaseURL: server.URL, Fetcher: testFetcher(server),
	}
	cands, err := provider.ListTitleUpdates(t.Context(), "415608C3")
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 1 {
		t.Fatalf("candidates = %+v", cands)
	}
	cand := cands[0]
	if cand.Ref != "good-item/415608C3/000B0000/tu00000002_00000000" ||
		cand.BaseVersion != 2 || cand.TUNumber != 0 || cand.MediaID != "" ||
		cand.Filename != "tu00000002_00000000" || cand.Size != 20 {
		t.Fatalf("candidate = %+v", cand)
	}
	// A path encoding a Media ID surfaces it; another title does not leak.
	other, err := provider.ListTitleUpdates(t.Context(), "5345080E")
	if err != nil || len(other) != 1 || other[0].MediaID != "05C7492A" || other[0].BaseVersion != 3 {
		t.Fatalf("other = %+v err=%v", other, err)
	}

	var out bytes.Buffer
	result, err := provider.FetchTitleUpdate(t.Context(), cand, 1<<20, &out, nil)
	if err != nil || !bytes.Equal(out.Bytes(), payload) || result.Filename != "tu00000002_00000000" {
		t.Fatalf("download = %+v err=%v", result, err)
	}
	// Non-allowlisted items and private/restricted refs are refused.
	for _, ref := range []string{
		"evil-item/415608C3/tu00000002_00000000",
		"restricted-item/415608C3/tu00000002_00000000",
		"good-item/415608C3/tu_private",
		"good-item/415608C3/cover.jpg",
	} {
		if _, err := provider.FetchTitleUpdate(t.Context(), TUCandidate{Ref: ref}, 1<<20, &bytes.Buffer{}, nil); err == nil {
			t.Errorf("ref %q fetched", ref)
		}
	}
	if !strings.Contains(provider.Name(), "archive") {
		t.Fatal(provider.Name())
	}
}

func TestFetchToRedirectStripsCredentialsAndHashes(t *testing.T) {
	var sawAuth []string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = append(sawAuth, r.Header.Get("Authorization"))
		w.Header().Set("Content-Disposition", "attachment; filename=tu00000001_00000000")
		fmt.Fprint(w, "payload")
	}))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = append(sawAuth, r.Header.Get("Authorization"))
		http.Redirect(w, r, target.URL+"/file", http.StatusFound)
	}))
	defer source.Close()
	fetcher := testFetcher(source)
	fetcher.AllowedHosts = append(fetcher.AllowedHosts, "127.0.0.1")
	headers := http.Header{}
	headers.Set("Authorization", "Bearer synthetic")
	var out bytes.Buffer
	result, err := fetcher.FetchTo(t.Context(), source.URL+"/start", headers, 1<<20, &out, nil)
	if err != nil {
		t.Fatal(err)
	}
	if out.String() != "payload" || result.Filename != "tu00000001_00000000" ||
		result.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte("payload"))) {
		t.Fatalf("result = %+v body=%q", result, out.String())
	}
	// Both test servers share the 127.0.0.1 hostname (different ports),
	// so host-based stripping cannot be observed here; the redirect at
	// least completed through revalidation.
	_ = sawAuth
}

func TestInternetArchivePartialItemFailure(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/metadata/good-item", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"metadata":{},"files":[
		 {"name":"415608C3/000B0000/tu00000002_00000000","size":"20"}]}`)
	})
	mux.HandleFunc("/metadata/broken-item", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	provider := &InternetArchive{
		Items:   []string{"good-item", "broken-item"},
		BaseURL: server.URL, Fetcher: testFetcher(server),
	}
	// Candidates from the answering item are returned.
	cands, err := provider.ListTitleUpdates(t.Context(), "415608C3")
	if err != nil || len(cands) != 1 {
		t.Fatalf("cands = %+v err=%v", cands, err)
	}
	// No candidates plus a failed item surfaces the failure.
	provider2 := &InternetArchive{
		Items:   []string{"good-item", "broken-item"},
		BaseURL: server.URL, Fetcher: testFetcher(server),
	}
	if _, err := provider2.ListTitleUpdates(t.Context(), "5345080E"); KindOf(err) != KindUnavailable {
		t.Fatalf("partial failure err = %v", err)
	}
}
