package nas

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const authLoginJSON = `{"username":"tester","password":"synthetic-password"}`

func authRouter(a *Auth) http.Handler {
	m := http.NewServeMux()
	a.Register(m)
	m.HandleFunc("/api/v1/test", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	return a.Protect(m)
}

func callAuth(t *testing.T, h http.Handler, method, route, body string, cookie *http.Cookie, csrf string, status int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, route, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if cookie != nil {
		r.AddCookie(cookie)
	}
	if csrf != "" {
		r.Header.Set("X-CSRF-Token", csrf)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s %s: got %d, expected %d", method, route, w.Code, status)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("cacheable response")
	}
	return w
}

func authLogin(t *testing.T, h http.Handler, old *http.Cookie, body string) (*http.Cookie, string) {
	t.Helper()
	w := callAuth(t, h, "POST", authPrefix+"login", body, old, "", 200)
	var s authSession
	if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil || !s.Authenticated || !s.Configured || s.Username != "tester" || s.CSRF == "" || s.Expires == "" {
		t.Fatal("invalid login response")
	}
	c := w.Result().Cookies()[0]
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode || c.Path != "/" || !strings.HasPrefix(c.Name, "__Host-") || c.Expires.Before(time.Now()) {
		t.Fatal("insecure cookie")
	}
	if strings.Contains(w.Body.String(), c.Value) || strings.Contains(w.Body.String(), "synthetic-password") {
		t.Fatal("credential exposure")
	}
	return c, s.CSRF
}

func TestAdminLifecycle(t *testing.T) {
	d := t.TempDir()
	a, err := OpenAuth(d, true)
	if err != nil {
		t.Fatal(err)
	}
	h := authRouter(a)
	w := callAuth(t, h, "GET", authPrefix+"session", "", nil, "", 200)
	if !strings.Contains(w.Body.String(), `"configured":false`) {
		t.Fatal("missing bootstrap status")
	}
	callAuth(t, h, "POST", authPrefix+"login", authLoginJSON, nil, "", 503)
	callAuth(t, h, "POST", "/api/v1/auth%2Flogin", authLoginJSON, nil, "", 401)
	for _, route := range []string{"/api/v1/test", authPrefix + "session/../session", authPrefix + "login", authPrefix + "session/", "/api/v1/authentication"} {
		callAuth(t, h, "GET", route, "", nil, "", 401)
	}
	if Setup(d, "tester", "short", false) == nil || Setup(d, "tester", "synthetic-password", true) == nil {
		t.Fatal("unsafe setup")
	}
	if err := Setup(d, "tester", "synthetic-password", false); err != nil {
		t.Fatal(err)
	}
	if Setup(d, "tester", "replacement-password", false) == nil {
		t.Fatal("reinitialized")
	}
	p := filepath.Join(d, adminFile)
	st, err := os.Stat(p)
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatal("credentials are not private")
	}
	b, err := os.ReadFile(p)
	if err != nil || strings.Contains(string(b), "synthetic-password") {
		t.Fatal("plaintext password")
	}
	callAuth(t, h, "POST", authPrefix+"login", strings.Replace(authLoginJSON, "tester", "unknown", 1), nil, "", 401)
	c, _ := authLogin(t, h, nil, authLoginJSON)
	different, csrf := authLogin(t, h, c, authLoginJSON)
	if c.Value == different.Value {
		t.Fatal("session fixation")
	}
	callAuth(t, h, "GET", "/api/v1/test", "", c, "", 401)
	callAuth(t, h, "GET", "/api/v1/test", "", different, "", 204)
	callAuth(t, h, "POST", authPrefix+"logout", "{}", different, "", 403)
	callAuth(t, h, "POST", authPrefix+"logout", "{}", different, "wrong", 403)
	callAuth(t, h, "POST", authPrefix+"logout", "{}", different, csrf, 200)
	callAuth(t, h, "GET", "/api/v1/test", "", different, "", 401)
}

func TestPasswordChangeRevokesAll(t *testing.T) {
	d := t.TempDir()
	if err := Setup(d, "tester", "synthetic-password", false); err != nil {
		t.Fatal(err)
	}
	a, err := OpenAuth(d, true)
	if err != nil {
		t.Fatal(err)
	}
	h := authRouter(a)
	c1, csrf := authLogin(t, h, nil, authLoginJSON)
	c2, _ := authLogin(t, h, nil, authLoginJSON)
	change := `{"currentPassword":"synthetic-password","newPassword":"replacement-password"}`
	callAuth(t, h, "POST", authPrefix+"password", change, c1, "", 403)
	callAuth(t, h, "POST", authPrefix+"password", strings.Replace(change, "synthetic", "incorrect", 1), c1, csrf, 401)
	callAuth(t, h, "POST", authPrefix+"password", change, c1, csrf, 200)
	for _, c := range []*http.Cookie{c1, c2} {
		callAuth(t, h, "GET", "/api/v1/test", "", c, "", 401)
	}
	a, err = OpenAuth(d, true)
	if err != nil {
		t.Fatal(err)
	}
	h = authRouter(a)
	callAuth(t, h, "POST", authPrefix+"login", authLoginJSON, nil, "", 401)
	c3, _ := authLogin(t, h, nil, strings.Replace(authLoginJSON, "synthetic", "replacement", 1))
	if err := Setup(d, "tester", "reset-password", true); err != nil {
		t.Fatal(err)
	}
	callAuth(t, h, "GET", "/api/v1/test", "", c3, "", 401)
	c4, _ := authLogin(t, h, nil, strings.Replace(authLoginJSON, "synthetic", "reset", 1))
	a.sessions[c4.Value] = ticket{until: time.Now().Add(-time.Hour)}
	callAuth(t, h, "GET", "/api/v1/test", "", c4, "", 401)
}

func TestAuthThrottling(t *testing.T) {
	a, err := OpenAuth(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	h := authRouter(a)
	for range 5 {
		callAuth(t, h, "POST", authPrefix+"login", authLoginJSON, nil, "", 503)
	}
	callAuth(t, h, "POST", authPrefix+"login", authLoginJSON, nil, "", 429)
	for i := 0; i < 25; i++ {
		if !a.allow(string(rune('A' + i))) {
			t.Fatal("early throttle")
		}
	}
	if a.allow("more") {
		t.Fatal("global rate not bounded")
	}
	for i := range a.attempts {
		a.attempts[i].at = time.Now().Add(-2 * time.Minute)
	}
	if !a.allow("more") || len(a.attempts) != 1 {
		t.Fatal("attempts not expired")
	}
}

func TestAuthRejectsUnsafeStorage(t *testing.T) {
	d := t.TempDir()
	p := filepath.Join(d, adminFile)
	if err := os.WriteFile(p, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenAuth(d, false); err == nil {
		t.Fatal("corrupt file accepted")
	}
	other := t.TempDir()
	if err := os.Symlink(p, filepath.Join(other, adminFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenAuth(other, false); err == nil {
		t.Fatal("symlink accepted")
	}
	if Setup(other, "tester", "synthetic-password", true) == nil {
		t.Fatal("symlink reset")
	}
}

func TestRevokeOtherSessions(t *testing.T) {
	d := t.TempDir()
	if err := Setup(d, "tester", "synthetic-password", false); err != nil {
		t.Fatal(err)
	}
	a, err := OpenAuth(d, true)
	if err != nil {
		t.Fatal(err)
	}
	h := authRouter(a)
	first, _ := authLogin(t, h, nil, authLoginJSON)
	second, csrf := authLogin(t, h, nil, authLoginJSON)
	callAuth(t, h, "POST", authPrefix+"revoke", "{}", second, csrf, 200)
	callAuth(t, h, "GET", "/api/v1/test", "", first, "", 401)
	callAuth(t, h, "GET", "/api/v1/test", "", second, "", 204)
}
