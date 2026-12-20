// Package nas serves the independent, single-administrator NAS application.
package nas

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"godsend/services/library"
)

const Version = "1.0.1"

type event struct {
	At     time.Time `json:"at"`
	Action string    `json:"action"`
	Status int       `json:"status"`
}
type Server struct {
	origin, host string
	auth         *Auth
	assets       fs.FS
	api          http.Handler
	jobs         *jobs
	batch        *library.BatchEngine
	tu           *library.TitleUpdateEngine
	conversion   *library.ConversionEngine
	mu           sync.Mutex
	events       []event
}

func respond(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
func fail(w http.ResponseWriter, status int, code string) {
	respond(w, status, map[string]string{"error": code})
}

func decode(w http.ResponseWriter, r *http.Request, value any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	dec.DisallowUnknownFields()
	if err := dec.Decode(value); err != nil || dec.Decode(new(any)) != io.EOF {
		fail(w, 400, "invalid_request")
		return false
	}
	return true
}

// Options carries optional server wiring. DownloadsDir is the title
// update staging area; empty means /downloads. When it is absent or
// unwritable, downloads/imports are disabled and everything else works.
type Options struct {
	Console      *Console
	DownloadsDir string
	// WorkspaceDir/OutputDir are the conversion areas; empty means
	// /workspace and /output. Absent or unwritable areas disable
	// conversion while everything else works.
	WorkspaceDir string
	OutputDir    string
}

func New(idx *library.Index, auth *Auth, origin string, assets fs.FS, console ...*Console) (*Server, error) {
	opts := Options{DownloadsDir: "/downloads"}
	if len(console) > 0 {
		opts.Console = console[0]
	}
	return NewWithOptions(idx, auth, origin, assets, opts)
}

func NewWithOptions(idx *library.Index, auth *Auth, origin string, assets fs.FS, opts Options) (*Server, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" || u.User != nil || origin != u.Scheme+"://"+u.Host || u.Scheme != "https" && u.Scheme != "http" || (u.Scheme == "https") != auth.secure {
		return nil, errors.New("invalid origin")
	}
	if _, err = fs.Stat(assets, "index.html"); err != nil {
		return nil, errors.New("missing frontend build")
	}
	j, err := newJobs(idx)
	if err != nil {
		return nil, err
	}
	// Batch engine construction reconciles jobs a previous process left
	// running to interrupted/resumable.
	batch, err := library.NewBatchEngine(idx, resolveBatchProviders(idx), library.BatchEngineOptions{})
	if err != nil {
		return nil, err
	}
	// Opt-in auto-retrieve-missing after scans (setting default off).
	j.worker.SetScanCompleteHook(func() { batch.MaybeAutoRetrieve(context.Background()) })
	downloadsDir := opts.DownloadsDir
	if downloadsDir == "" {
		downloadsDir = "/downloads"
	}
	tu, err := library.NewTitleUpdateEngine(idx, resolveTUProviders(idx),
		library.TitleUpdateEngineOptions{DownloadsDir: downloadsDir})
	if err != nil {
		return nil, err
	}
	workspaceDir := opts.WorkspaceDir
	if workspaceDir == "" {
		workspaceDir = "/workspace"
	}
	outputDir := opts.OutputDir
	if outputDir == "" {
		outputDir = "/output"
	}
	conversion, err := library.NewConversionEngine(idx, resolveCompressatorium(idx),
		library.ConversionEngineOptions{
			WorkspaceDir: workspaceDir, OutputDir: outputDir, DownloadsDir: downloadsDir,
		})
	if err != nil {
		return nil, err
	}
	s := &Server{auth: auth, origin: origin, host: u.Host, assets: assets, jobs: j, batch: batch, tu: tu, conversion: conversion}
	mux := http.NewServeMux()
	auth.Register(mux)
	j.register(mux)
	registerCatalog(mux, idx)
	registerBatch(mux, idx, batch)
	registerTitleUpdates(mux, idx, tu)
	registerConversion(mux, idx, conversion)
	registerUnifiedJobs(mux, idx, j, batch, tu, conversion)
	if opts.Console != nil {
		opts.Console.register(mux, idx, j)
	}
	mux.HandleFunc("GET /api/v1/dashboard", func(w http.ResponseWriter, r *http.Request) {
		stats, err := publicStats(r.Context(), idx)
		if err != nil {
			fail(w, 503, "catalog_unavailable")
			return
		}
		current, last, availability, proof, err := j.summary(r.Context())
		if err != nil {
			fail(w, 503, "catalog_unavailable")
			return
		}
		var indexedAt string
		if report, e := idx.LastScan(r.Context()); e == nil {
			indexedAt = report.Started.Add(report.Duration).UTC().Format(time.RFC3339Nano)
		} else if !errors.Is(e, sql.ErrNoRows) {
			fail(w, 503, "catalog_unavailable")
			return
		}
		respond(w, 200, struct {
			LastIndexedAt     string   `json:"lastIndexedAt,omitempty"`
			Stats             statsDTO `json:"stats"`
			Current           *jobDTO  `json:"current"`
			Last              *jobDTO  `json:"last"`
			Availability      string   `json:"availability"`
			MountConfirmation string   `json:"mountConfirmation,omitempty"`
			Version           string   `json:"version"`
		}{indexedAt, stats, current, last, availability, proof, Version})
	})
	mux.HandleFunc("GET /api/v1/settings", func(w http.ResponseWriter, r *http.Request) {
		respond(w, 200, map[string]any{"version": Version, "storage": "Local SQLite", "library": "Read only", "secure": auth.secure})
	})
	mux.HandleFunc("GET /api/v1/logs", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		entries := append([]event{}, s.events...)
		s.mu.Unlock()
		respond(w, 200, map[string]any{"items": entries})
	})
	s.api = auth.Protect(mux)
	return s, nil
}
func (s *Server) Close() { s.jobs.close(); s.batch.Close(); s.tu.Close(); s.conversion.Close() }

// No client-controlled path, header, query or error text in the event stream.
type result struct {
	http.ResponseWriter
	status int
}

func (r *result) WriteHeader(code int) { r.status = code; r.ResponseWriter.WriteHeader(code) }
func (s *Server) record(action string, status int) {
	e := event{time.Now().UTC(), action, status}
	s.mu.Lock()
	s.events = append([]event{e}, s.events...)
	if len(s.events) > 100 {
		s.events = s.events[:100]
	}
	s.mu.Unlock()
	slog.Info("management request", "action", action, "status", status)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; font-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	if s.auth.secure {
		h.Set("Strict-Transport-Security", "max-age=31536000")
	}
	if !strings.EqualFold(r.Host, s.host) || r.URL.IsAbs() {
		fail(w, 403, "invalid_host")
		return
	}
	origin := r.Header.Values("Origin")
	// A click from a dashboard on another scheme is cross-site. Only allow
	// user-activated top-level navigation to the public static shell.
	shellNavigation := r.Method == http.MethodGet && r.URL.Path == "/" &&
		r.URL.RawPath == "" && len(origin) == 0 &&
		r.Header.Get("Sec-Fetch-Mode") == "navigate" &&
		r.Header.Get("Sec-Fetch-Dest") == "document" &&
		r.Header.Get("Sec-Fetch-User") == "?1"
	if len(origin) > 1 || len(origin) == 1 && origin[0] != s.origin || r.Method == "POST" && len(origin) != 1 ||
		(r.Header.Get("Sec-Fetch-Site") == "cross-site" && !shellNavigation) {
		fail(w, 403, "invalid_origin")
		return
	}
	p := r.URL.Path
	if path.Clean(p) != p || r.URL.RawPath != "" || strings.ContainsAny(p, "\\\x00") {
		fail(w, 400, "invalid_path")
		return
	}
	if r.Method != "GET" && r.Method != "HEAD" && r.Method != "POST" {
		fail(w, 405, "method_not_allowed")
		return
	}
	if r.Method == "POST" {
		ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || ct != "application/json" {
			fail(w, 415, "json_required")
			return
		}
	}
	if strings.HasPrefix(p, "/api/v1/") {
		if r.Method == "POST" {
			rec := &result{w, 200}
			s.api.ServeHTTP(rec, r)
			action := "Management request"
			switch p {
			case authPrefix + "login":
				action = "Sign in"
			case authPrefix + "revoke":
				action = "Revoke other sessions"
			case authPrefix + "password":
				action = "Password change"
			case authPrefix + "logout":
				action = "Sign out"
			case "/api/v1/scans":
				action = "Start scan"
			default:
				if strings.HasPrefix(p, "/api/v1/scans/") && strings.HasSuffix(p, "/cancel") {
					action = "Cancel scan"
				}
				if strings.HasPrefix(p, "/api/v1/jobs/") {
					// Fixed names only: type/id stay out of the log.
					switch {
					case strings.HasSuffix(p, "/pause"):
						action = "Pause job"
					case strings.HasSuffix(p, "/resume"):
						action = "Resume job"
					case strings.HasSuffix(p, "/cancel"):
						action = "Cancel job"
					case strings.HasSuffix(p, "/retry-failed"):
						action = "Retry failed job items"
					}
				}
			}
			s.record(action, rec.status)
			return
		}
		s.api.ServeHTTP(w, r)
		return
	}
	if r.Method == "POST" {
		fail(w, 404, "not_found")
		return
	}
	switch p {
	case "/healthz":
		respond(w, 200, map[string]bool{"ok": true})
	case "/readyz":
		state, err := s.auth.lookup("")
		if err != nil || !state.Configured {
			respond(w, 503, map[string]bool{"ok": false})
			return
		}
		respond(w, 200, map[string]bool{"ok": true})
	default:
		if p == "/" {
			p = "/index.html"
		} else if !strings.HasPrefix(p, "/assets/") {
			fail(w, 404, "not_found")
			return
		}
		name := strings.TrimPrefix(p, "/")
		if !fs.ValidPath(name) {
			fail(w, 404, "not_found")
			return
		}
		b, err := fs.ReadFile(s.assets, name)
		if err != nil {
			fail(w, 404, "not_found")
			return
		}
		h.Set("Content-Type", mime.TypeByExtension(path.Ext(name)))
		_, _ = w.Write(b)
	}
}
