package metadata

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type compressatoriumMock struct {
	mu       sync.Mutex
	requests []string
	auth     []string
	header   []string
	submit   map[string]string
}

func (m *compressatoriumMock) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.requests = append(m.requests, r.Method+" "+r.URL.Path)
		m.auth = append(m.auth, r.Header.Get("Authorization"))
		m.header = append(m.header, r.Header.Get("X-Compressatorium-Token"))
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/health":
			_, _ = w.Write([]byte(`{"status":"ok","version":"2.0.1"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/tools":
			_, _ = w.Write([]byte(`{"available":["zar_compress",{"name":"xiso_rewrite"}],"unavailable":["god"]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/jobs":
			body, _ := io.ReadAll(r.Body)
			m.mu.Lock()
			_ = json.Unmarshal(body, &m.submit)
			m.mu.Unlock()
			_, _ = w.Write([]byte(`{"id":42,"status":"queued"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/jobs/42":
			_, _ = w.Write([]byte(`{"id":42,"status":"completed","progress":1,"output_path":"/shared/workspace/game.zar"}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/api/jobs/42":
			_, _ = w.Write([]byte(`{"status":"cancelled"}`))
		default:
			http.NotFound(w, r)
		}
	})
}

func TestCompressatoriumClient(t *testing.T) {
	mock := &compressatoriumMock{}
	server := httptest.NewServer(mock.handler())
	defer server.Close()
	client := &Compressatorium{BaseURL: server.URL, Token: "s3cret-token"}

	status, err := client.Test(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if status.Version != "2.0.1" || len(status.Capabilities) != 2 ||
		status.Capabilities[0] != "iso-to-zar" || status.Capabilities[1] != "iso-to-xiso-external" {
		t.Fatalf("status wrong: %+v", status)
	}
	id, err := client.Submit(t.Context(), "/shared/workspace/game.iso", "zar_compress")
	if err != nil || id != "42" {
		t.Fatalf("submit: %q %v", id, err)
	}
	if mock.submit["file_path"] != "/shared/workspace/game.iso" || mock.submit["mode"] != "zar_compress" {
		t.Fatalf("submit body: %v", mock.submit)
	}
	job, err := client.Poll(t.Context(), id)
	if err != nil || job.Status != "completed" || job.Progress != 100 ||
		job.OutputPath != "/shared/workspace/game.zar" {
		t.Fatalf("poll: %+v %v", job, err)
	}
	if err := client.Cancel(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	for n := range mock.requests {
		if mock.auth[n] != "Bearer s3cret-token" || mock.header[n] != "s3cret-token" {
			t.Fatalf("auth headers missing on %s: %q %q", mock.requests[n], mock.auth[n], mock.header[n])
		}
	}
	if _, err := client.Submit(t.Context(), "/shared/x.iso", "god"); err == nil {
		t.Fatal("unsupported mode accepted")
	}
}

func TestCompressatoriumAuthAndRedirectAndLinkLocal(t *testing.T) {
	unauthorized := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer unauthorized.Close()
	client := &Compressatorium{BaseURL: unauthorized.URL, Token: "wrong"}
	if _, err := client.Test(t.Context()); KindOf(err) != KindAuth {
		t.Fatalf("auth error kind: %v", err)
	}

	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer redirect.Close()
	client = &Compressatorium{BaseURL: redirect.URL, Token: "tok"}
	if _, err := client.Test(t.Context()); err == nil {
		t.Fatal("redirect was followed")
	} else if strings.Contains(err.Error(), "169.254") {
		t.Fatalf("error leaks redirect target: %v", err)
	}

	// Link-local/cloud-metadata base URLs are refused before dialing.
	client = &Compressatorium{BaseURL: "http://169.254.169.254:8080"}
	if _, err := client.Test(context.Background()); err == nil {
		t.Fatal("link-local base URL accepted")
	}
	// Credentials in the URL are refused.
	client = &Compressatorium{BaseURL: "http://user:pass@example.local:8080"}
	if _, err := client.Test(context.Background()); err == nil {
		t.Fatal("credentialed base URL accepted")
	}
}
