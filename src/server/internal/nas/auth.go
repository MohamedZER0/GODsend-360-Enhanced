package nas

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"net"
	"net/http"
	"sync"
	"time"
)

const (
	authPrefix  = "/api/v1/auth/"
	sessionLife = 12 * time.Hour
	maxSessions = 32
)

type authSession struct {
	Authenticated bool   `json:"authenticated"`
	Configured    bool   `json:"configured"`
	Username      string `json:"username,omitempty"`
	CSRF          string `json:"csrf,omitempty"`
	Expires       string `json:"expires,omitempty"`
}

type ticket struct {
	csrf  string
	until time.Time
}

type Auth struct {
	dir      string
	secure   bool
	mu       sync.Mutex
	admin    credential
	sessions map[string]ticket

	// Serialize memory-hard operations without blocking catalog reads.
	hashMu   sync.Mutex
	attempts []attempt
}

type attempt struct {
	ip string
	at time.Time
}

func OpenAuth(dataDir string, secure bool) (*Auth, error) {
	if dataDir == "" {
		return nil, errAdminStore
	}
	c, err := loadAdmin(dataDir)
	if err != nil {
		return nil, err
	}
	return &Auth{dir: dataDir, secure: secure, admin: c, sessions: make(map[string]ticket)}, nil
}

func (a *Auth) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET "+authPrefix+"session", a.session)
	mux.HandleFunc("POST "+authPrefix+"login", a.login)
	mux.HandleFunc("POST "+authPrefix+"logout", a.logout)
	mux.HandleFunc("POST "+authPrefix+"revoke", a.revoke)
	mux.HandleFunc("POST "+authPrefix+"password", a.password)
}

func (a *Auth) cookieName() string {
	if a.secure {
		return "__Host-nas"
	}
	return "nas_session"
}

func (a *Auth) key(r *http.Request) string {
	c, err := r.Cookie(a.cookieName())
	if err != nil {
		return ""
	}
	return c.Value
}

func (a *Auth) setCookie(w http.ResponseWriter, id string, expires time.Time) {
	c := http.Cookie{Name: a.cookieName(), Value: id, Path: "/", HttpOnly: true, Secure: a.secure, SameSite: http.SameSiteStrictMode, Expires: expires}
	if id == "" {
		c.MaxAge = -1
	}
	http.SetCookie(w, &c)
}

// Caller holds mu. A local reset, removal or inaccessible record revokes
// every session, including tickets issued in a different browser.
func (a *Auth) refresh() error {
	c, err := loadAdmin(a.dir)
	if !bytes.Equal(a.admin.Hash, c.Hash) || a.admin.Username != c.Username || !bytes.Equal(a.admin.Salt, c.Salt) {
		clear(a.sessions)
		a.admin = c
	}
	return err
}

func (a *Auth) lookup(id string) (authSession, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.refresh(); err != nil {
		return authSession{}, err
	}
	s := authSession{Configured: a.admin.Version != 0}
	if t, ok := a.sessions[id]; ok {
		if time.Now().Before(t.until) {
			s.Authenticated = true
			s.Username = a.admin.Username
			s.CSRF = t.csrf
			s.Expires = t.until.UTC().Format(time.RFC3339)
		} else {
			delete(a.sessions, id)
		}
	}
	return s, nil
}

// Protect wraps the entire API mux. Only two exact method/path pairs are public.
func (a *Auth) Protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		public := (r.Method == "GET" && r.URL.Path == authPrefix+"session") || (r.Method == "POST" && r.URL.Path == authPrefix+"login")
		if !public || r.URL.EscapedPath() != r.URL.Path {
			s, err := a.lookup(a.key(r))
			switch {
			case err != nil:
				fail(w, 503, "auth_unavailable")
				return
			case !s.Authenticated:
				fail(w, 401, "unauthorized")
				return
			case r.Method != "GET" && r.Method != "HEAD" && subtle.ConstantTimeCompare([]byte(s.CSRF), []byte(r.Header.Get("X-CSRF-Token"))) != 1:
				fail(w, 403, "csrf")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (a *Auth) session(w http.ResponseWriter, r *http.Request) {
	s, err := a.lookup(a.key(r))
	if err != nil {
		fail(w, 503, "auth_unavailable")
		return
	}
	respond(w, 200, s)
}

func token() string {
	var b [32]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// Called with hashMu held. At most 30 timestamps, independent of the number
// of remote addresses. Proxy headers are deliberately ignored.
func (a *Auth) allow(remote string) bool {
	ip, _, err := net.SplitHostPort(remote)
	if err != nil {
		ip = remote
	}
	now := time.Now()
	count := 0
	recent := a.attempts[:0]
	for _, t := range a.attempts {
		if now.Sub(t.at) < time.Minute {
			recent = append(recent, t)
			if t.ip == ip {
				count++
			}
		}
	}
	a.attempts = recent
	if count >= 5 || len(recent) >= 30 {
		return false
	}
	a.attempts = append(recent, attempt{ip, now})
	return true
}

func (a *Auth) begin(w http.ResponseWriter, r *http.Request) bool {
	if a.hashMu.TryLock() {
		if a.allow(r.RemoteAddr) {
			return true
		}
		a.hashMu.Unlock()
	}
	w.Header().Set("Retry-After", "60")
	fail(w, 429, "rate_limited")
	return false
}

func (a *Auth) login(w http.ResponseWriter, r *http.Request) {
	var body struct{ Username, Password string }
	if !decode(w, r, &body) || !a.begin(w, r) {
		return
	}
	defer a.hashMu.Unlock()
	a.mu.Lock()
	err := a.refresh()
	c := a.admin
	a.mu.Unlock()
	if err != nil || c.Version == 0 {
		fail(w, 503, "auth_unavailable")
		return
	}
	if len(body.Password) > 1024 || !c.matches(body.Username, body.Password) {
		fail(w, 401, "invalid_credentials")
		return
	}
	id := token()
	t := ticket{token(), time.Now().Add(sessionLife).UTC().Truncate(time.Second)}
	a.mu.Lock()
	if a.refresh() != nil || !bytes.Equal(a.admin.Hash, c.Hash) {
		a.mu.Unlock()
		fail(w, 401, "unauthorized")
		return
	}
	delete(a.sessions, a.key(r))
	if len(a.sessions) >= maxSessions {
		var oldest string
		for k, v := range a.sessions {
			if oldest == "" || v.until.Before(a.sessions[oldest].until) {
				oldest = k
			}
		}
		delete(a.sessions, oldest)
	}
	a.sessions[id] = t
	a.mu.Unlock()
	a.setCookie(w, id, t.until)
	respond(w, 200, authSession{true, true, c.Username, t.csrf, t.until.Format(time.RFC3339)})
}

func (a *Auth) logout(w http.ResponseWriter, r *http.Request) {
	if !decode(w, r, &struct{}{}) {
		return
	}
	a.mu.Lock()
	delete(a.sessions, a.key(r))
	a.mu.Unlock()
	a.setCookie(w, "", time.Time{})
	respond(w, 200, authSession{Configured: true})
}

func (a *Auth) password(w http.ResponseWriter, r *http.Request) {
	var body struct{ CurrentPassword, NewPassword string }
	if !decode(w, r, &body) || !a.begin(w, r) {
		return
	}
	defer a.hashMu.Unlock()
	if !validPassword(body.NewPassword) || body.CurrentPassword == body.NewPassword {
		fail(w, 400, "invalid_password")
		return
	}
	s, err := a.lookup(a.key(r))
	if err != nil || !s.Authenticated {
		fail(w, 401, "unauthorized")
		return
	}
	a.mu.Lock()
	c := a.admin
	a.mu.Unlock()
	if len(body.CurrentPassword) > 1024 || !c.matches(s.Username, body.CurrentPassword) {
		fail(w, 401, "invalid_credentials")
		return
	}
	if saveAdmin(a.dir, c.Username, body.NewPassword, true) != nil {
		fail(w, 503, "auth_unavailable")
		return
	}
	a.mu.Lock()
	clear(a.sessions)
	a.mu.Unlock()
	a.setCookie(w, "", time.Time{})
	respond(w, 200, authSession{Configured: true})
}

// revoke terminates all other sessions without revealing their keys.
func (a *Auth) revoke(w http.ResponseWriter, r *http.Request) {
	if !decode(w, r, &struct{}{}) {
		return
	}
	id := a.key(r)
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.sessions[id]; !ok {
		fail(w, 401, "unauthorized")
		return
	}
	for k := range a.sessions {
		if k != id {
			delete(a.sessions, k)
		}
	}
	respond(w, 200, map[string]bool{"ok": true})
}
