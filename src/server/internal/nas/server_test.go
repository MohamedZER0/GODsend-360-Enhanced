package nas

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"godsend/services/library"
)

const testNASOrigin = "https://nas.test:19360"

type nasBrowser struct {
	t                          *testing.T
	srv                        *Server
	cookie                     *http.Cookie
	csrf, password, root, data string
}

func (b *nasBrowser) request(method, path, body string, edit func(*http.Request)) *httptest.ResponseRecorder {
	b.t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = "nas.test:19360"
	if b.cookie != nil {
		r.AddCookie(b.cookie)
	}
	if method == "POST" {
		r.Header.Set("Origin", testNASOrigin)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-CSRF-Token", b.csrf)
	}
	if edit != nil {
		edit(r)
	}
	w := httptest.NewRecorder()
	b.srv.ServeHTTP(w, r)
	for _, private := range []string{b.password, b.data, b.root, "private-folder", "admin.json", "catalog.sqlite", "E0000123456789AB"} {
		if strings.Contains(w.Body.String(), private) {
			b.t.Fatalf("%s leaked private data", path)
		}
	}
	if b.cookie != nil && strings.Contains(w.Body.String(), b.cookie.Value) {
		b.t.Fatalf("%s exposed a session cookie", path)
	}
	if !strings.HasPrefix(path, "/api/v1/auth/") && b.csrf != "" && strings.Contains(w.Body.String(), b.csrf) {
		b.t.Errorf("%s leaked CSRF token", path)
	}
	if w.Header().Get("Access-Control-Allow-Origin") == "*" {
		b.t.Errorf("wildcard CORS at %s", path)
	}
	return w
}

func (b *nasBrowser) get(path string, status int) *httptest.ResponseRecorder {
	b.t.Helper()
	w := b.request("GET", path, "", nil)
	if w.Code != status {
		b.t.Fatalf("%s returned %d, want %d", path, w.Code, status)
	}
	return w
}

func (b *nasBrowser) login() {
	b.t.Helper()
	w := b.request("POST", "/api/v1/auth/login", fmt.Sprintf(`{"username":"operator","password":%q}`, b.password), nil)
	var session struct {
		CSRF          string
		Authenticated bool
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &session) != nil || !session.Authenticated || session.CSRF == "" {
		b.t.Fatalf("invalid login response (%d)", w.Code)
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 {
		b.t.Fatal("expected one session cookie")
	}
	c := cookies[0]
	if c.Value == "" || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" || c.Domain != "" {
		b.t.Fatal("unsafe session cookie")
	}
	b.cookie, b.csrf = c, session.CSRF
}

func TestManagementBoundary(t *testing.T) {
	b := &nasBrowser{t: t, root: t.TempDir(), data: t.TempDir(), password: rand.Text()}
	private := filepath.Join(b.root, "private-folder", "E0000123456789AB")
	if err := os.MkdirAll(private, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(private, "sample.iso"), []byte("fixture"), 0400); err != nil {
		t.Fatal(err)
	}
	if err := Setup(b.data, "operator", b.password, false); err != nil {
		t.Fatal(err)
	}
	start := func(seed bool) func() {
		idx, err := library.Open(b.data, b.root)
		if err != nil {
			t.Fatal(err)
		}
		if seed {
			if _, err := idx.Scan(t.Context(), library.Options{}); err != nil {
				t.Fatal(err)
			}
		}
		auth, err := OpenAuth(b.data, true)
		if err != nil {
			t.Fatal(err)
		}
		b.srv, err = New(idx, auth, testNASOrigin, fstest.MapFS{"index.html": {Data: []byte("synthetic shell")}})
		if err != nil {
			t.Fatal(err)
		}
		return func() {
			b.srv.Close()
			if err := idx.Close(); err != nil {
				t.Error(err)
			}
		}
	}
	func() {
		defer start(true)()
		t.Run("dashboard navigation", func(t *testing.T) {
			for _, tc := range []struct {
				method, path, mode, dest, user, origin string
				want                                   int
			}{
				{"GET", "/", "navigate", "document", "?1", "", 200},
				{"GET", "/", "navigate", "document", "", "", 403},
				{"GET", "/", "navigate", "iframe", "?1", "", 403},
				{"GET", "/", "cors", "empty", "?1", "", 403},
				{"GET", "/", "navigate", "document", "?1", "https://other.test", 403},
				{"GET", "/api/v1/library", "navigate", "document", "?1", "", 403},
				{"POST", "/api/v1/scans", "navigate", "document", "?1", testNASOrigin, 403},
				{"POST", "/", "navigate", "document", "?1", testNASOrigin, 403},
			} {
				w := b.request(tc.method, tc.path, "", func(r *http.Request) {
					r.Header.Set("Sec-Fetch-Site", "cross-site")
					r.Header.Set("Sec-Fetch-Mode", tc.mode)
					r.Header.Set("Sec-Fetch-Dest", tc.dest)
					if tc.user != "" {
						r.Header.Set("Sec-Fetch-User", tc.user)
					}
					if tc.origin != "" {
						r.Header.Set("Origin", tc.origin)
					}
				})
				if w.Code != tc.want || (tc.want == 200 && w.Body.String() != "synthetic shell") {
					t.Errorf("navigation %+v: got %d %q", tc, w.Code, w.Body.String())
				}
			}
		})
		for _, p := range []string{"/healthz", "/readyz"} {
			w := b.get(p, 200)
			if w.Body.Len() > 128 || strings.Contains(w.Body.String(), "operator") {
				t.Errorf("%s should expose minimal status", p)
			}
		}
		for _, p := range []string{"dashboard", "library", "library/statistics", "settings", "logs", "scans"} {
			b.get("/api/v1/"+p, 401)
		}
		const scan = "/api/v1/scans"
		const valid = `{"full":false}`
		if w := b.request("POST", scan, valid, nil); w.Code != 401 {
			t.Errorf("anonymous scan: %d", w.Code)
		}
		for _, p := range []string{"/api/v1/../dashboard", "/api%2fv1/library", "/%2e%2e/admin.json", "/api/v1/library/%2e%2e/settings", "/api/v1//library"} {
			if w := b.request("GET", p, "", nil); w.Code < 400 || w.Code >= 500 {
				t.Errorf("unsafe path %s: %d", p, w.Code)
			}
		}
		b.login()
		if w := b.request("GET", testNASOrigin+"/api/v1/library", "", nil); w.Code != 403 {
			t.Errorf("absolute request target: %d", w.Code)
		}
		if !strings.Contains(b.get("/api/v1/auth/session", 200).Body.String(), b.csrf) {
			t.Error("session does not match login")
		}
		for _, p := range []string{"dashboard", "library", "settings", "logs"} {
			w := b.get("/api/v1/"+p, 200)
			if !json.Valid(w.Body.Bytes()) || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
				t.Errorf("missing private JSON response for %s", p)
			}
		}
		for _, p := range []string{"/mcp", "/trigger", "/files/example.iso", "/browse", "/ftp/list", "/api/v1/missing"} {
			b.get(p, 404)
		}
		for name, edit := range map[string]func(*http.Request){
			"host":           func(r *http.Request) { r.Host = "other.test"; r.Header.Set("X-Forwarded-Host", "nas.test:19360") },
			"origin":         func(r *http.Request) { r.Header.Set("Origin", "https://nas.test:19361") },
			"missing origin": func(r *http.Request) { r.Header.Del("Origin") },
			"missing csrf":   func(r *http.Request) { r.Header.Del("X-CSRF-Token") },
			"invalid csrf":   func(r *http.Request) { r.Header.Set("X-CSRF-Token", "invalid") },
			"form":           func(r *http.Request) { r.Header.Set("Content-Type", "application/x-www-form-urlencoded") },
		} {
			if w := b.request("POST", scan, valid, edit); w.Code < 400 || w.Code >= 500 {
				t.Errorf("%s: got %d", name, w.Code)
			}
		}
		for _, body := range []string{`{"full":"true"}`, `{"full":true,"root":"../../admin.json"}`, valid + valid, "{"} {
			if w := b.request("POST", scan, body, nil); w.Code != 400 {
				t.Errorf("invalid scan body: %d", w.Code)
			}
		}
		b.get("/api/v1/logs", 200)
		if w := b.request("POST", scan, valid, nil); w.Code != 202 {
			t.Fatalf("valid scan: %d", w.Code)
		}
	}()
	if err := os.Rename(b.root, filepath.Join(t.TempDir(), "offline")); err != nil {
		t.Fatal(err)
	}
	defer start(false)()
	b.get("/healthz", 200)
	b.get("/readyz", 200)
	b.get("/api/v1/dashboard", 401)
	b.cookie, b.csrf = nil, ""
	b.login()
	var dashboard struct{ Availability string }
	if json.Unmarshal(b.get("/api/v1/dashboard", 200).Body.Bytes(), &dashboard) != nil || dashboard.Availability != "unavailable" {
		t.Error("offline library should be reported on dashboard")
	}
	b.get("/api/v1/library", 200)
	if err := os.WriteFile(filepath.Join(b.data, adminFile), []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	b.get("/readyz", 503)
	if w := b.get("/api/v1/library", 503); strings.TrimSpace(w.Body.String()) != `{"error":"auth_unavailable"}` {
		t.Error("credential storage error must be sanitized")
	}
}
