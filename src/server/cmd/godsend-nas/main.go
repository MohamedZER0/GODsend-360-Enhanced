//go:build linux

// Command godsend-nas serves only the local catalog and embedded browser UI.
package main

import (
	"context"
	"crypto/tls"
	"embed"
	"errors"
	"flag"
	"io"
	"io/fs"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"godsend/internal/nas"
	"godsend/services/library"
	"golang.org/x/sys/unix"
)

//go:embed web
var bundle embed.FS

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	if err := run(); err != nil {
		slog.Error("NAS stopped", "reason", err.Error())
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("listen", ":8080", "listen address")
	origin := flag.String("origin", os.Getenv("NAS_ORIGIN"), "exact browser origin including scheme and non-default port")
	root := flag.String("library", "/library", "read-only source")
	data := flag.String("data", "/data", "private persistent data")
	downloads := flag.String("downloads", downloadsDefault(), "writable title-update staging area (absent disables downloads/imports)")
	workspace := flag.String("workspace", envDirDefault("NAS_WORKSPACE_DIR", "/workspace"), "writable conversion workspace (absent disables conversion)")
	output := flag.String("output", envDirDefault("NAS_OUTPUT_DIR", "/output"), "writable conversion output area (absent disables conversion)")
	cert := flag.String("cert", "", "TLS certificate chain")
	key := flag.String("key", "", "TLS private key")
	local := flag.Bool("local-http", false, "allow HTTP only on a literal loopback address")
	create := flag.String("admin-init", "", "create the first administrator from stdin")
	reset := flag.String("admin-reset", "", "offline recovery from stdin")
	probe := flag.Bool("healthcheck", false, "verify local container HTTPS")
	ca := flag.String("ca", os.Getenv("NAS_CA"), "health check trust bundle")
	flag.Parse()
	if *probe {
		return health(*origin, *ca)
	}
	if flag.NArg() != 0 || *create != "" && *reset != "" {
		return errors.New("invalid arguments")
	}
	// A trusted, private application subdirectory keeps credentials apart
	// from catalog entries. Open validates storage separation and migrations.
	idx, err := library.Open(*data, *root)
	if err != nil {
		return errors.New("cannot open separate private catalog storage")
	}
	defer idx.Close()
	dir := filepath.Join(*data, "library-index")
	lock, err := os.Open(dir)
	if err != nil {
		return errors.New("cannot lock data directory")
	}
	defer lock.Close()
	if unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		return errors.New("data directory in use or not lockable")
	}
	if *create != "" || *reset != "" {
		st, err := os.Stdin.Stat()
		if err != nil || st.Mode()&os.ModeCharDevice != 0 {
			return errors.New("supply password on a private pipe")
		}
		b, err := io.ReadAll(io.LimitReader(os.Stdin, 1027))
		if err != nil {
			return errors.New("password input failed")
		}
		name := *create
		if *reset != "" {
			name = *reset
		}
		if nas.Setup(dir, name, strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r"), *reset != "") != nil {
			return errors.New("administrator setup failed: check account state, password policy and private storage")
		}
		slog.Info("administrator configured")
		return nil
	}
	if !validTransport(*addr, *origin, *cert, *key, *local) {
		return errors.New("configure HTTPS origin and TLS files or explicitly select loopback HTTP")
	}
	auth, err := nas.OpenAuth(dir, !*local)
	if err != nil {
		return errors.New("administrator record unavailable")
	}
	assets, _ := fs.Sub(bundle, "web/dist")
	console, err := nas.OpenConsole(dir, os.Getenv("NAS_XBOX_ENDPOINT"), os.Getenv("NAS_XBOX_PASSIVE"))
	if err != nil {
		return errors.New("invalid console configuration")
	}
	app, err := nas.NewWithOptions(idx, auth, *origin, assets, nas.Options{Console: console, DownloadsDir: *downloads, WorkspaceDir: *workspace, OutputDir: *output})
	if err != nil {
		return errors.New("cannot start NAS application: check origin, catalog and embedded UI build")
	}
	defer app.Close()
	var peer netip.Addr
	transport := &tls.Config{MinVersion: tls.VersionTLS12}
	if ip := os.Getenv("NAS_PROXY_IP"); ip != "" {
		peer, err = netip.ParseAddr(ip)
		if err != nil || *local || peer.IsUnspecified() || peer.IsMulticast() || peer.Zone() != "" {
			return errors.New("invalid proxy settings")
		}
		peer = peer.Unmap()
		transport.ClientCAs, err = loadCA("/tls/proxy-ca.crt")
		if err != nil {
			return err
		}
		transport.ClientAuth = tls.VerifyClientCertIfGiven
	}
	srv := &http.Server{Addr: *addr, Handler: boundary(app, peer), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 110 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16384, TLSConfig: transport, ErrorLog: log.New(io.Discard, "", 0)}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	done := make(chan error, 1)
	go func() {
		if *local {
			done <- srv.ListenAndServe()
		} else {
			done <- srv.ListenAndServeTLS(*cert, *key)
		}
	}()
	slog.Info("starting NAS", "version", nas.Version, "tls", !*local)
	select {
	case <-ctx.Done():
		timeout, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := srv.Shutdown(timeout); err != nil {
			srv.Close()
			return errors.New("shutdown timeout")
		}
		slog.Info("NAS stopped")
		return nil
	case <-done:
		return errors.New("listener or TLS configuration failed")
	}
}

func validTransport(addr, origin, cert, key string, local bool) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" || u.User != nil || origin != u.Scheme+"://"+u.Host {
		return false
	}
	if !local {
		return u.Scheme == "https" && cert != "" && key != ""
	}
	host, port, err := net.SplitHostPort(addr)
	return err == nil && net.ParseIP(host).IsLoopback() && u.Scheme == "http" && u.Host == net.JoinHostPort(host, port) && cert == "" && key == ""
}

// downloadsDefault honors NAS_DOWNLOADS_DIR, else the container mount.
func downloadsDefault() string {
	return envDirDefault("NAS_DOWNLOADS_DIR", "/downloads")
}

// envDirDefault honors an environment override for a writable area.
func envDirDefault(env, fallback string) string {
	if dir := os.Getenv(env); dir != "" {
		return dir
	}
	return fallback
}
