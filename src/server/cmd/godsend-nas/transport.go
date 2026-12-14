//go:build linux

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"
)

func loadCA(file string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(file)
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("invalid trust bundle")
	}
	return roots, nil
}

// Always dial the container loopback socket. Keep the public authority for Host,
// TLS SNI and certificate verification, even when the host port is different.
func health(origin, ca string) error {
	if !validTransport("", origin, "cert", "key", false) {
		return errors.New("invalid health origin")
	}
	u, _ := url.Parse(origin)
	roots, err := loadCA(ca)
	if err != nil {
		return err
	}
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: u.Hostname()},
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp4", "127.0.0.1:8080")
		},
	}
	defer tr.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", origin+"/healthz", nil)
	if err != nil {
		return errors.New("invalid probe request")
	}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return errors.New("health probe failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return errors.New("unhealthy")
	}
	return nil
}

// No forwarded value determines the origin, cookie policy or rate-limit key.
// Permit only redundant HTTPS and authority assertions from a pinned mTLS peer.
func boundary(next http.Handler, peer netip.Addr) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remote, err := netip.ParseAddrPort(r.RemoteAddr)
		probe := err == nil && remote.Addr().Unmap().IsLoopback() && r.Method == "GET" && r.URL.Path == "/healthz"
		trusted := peer.IsValid() && err == nil && remote.Addr().Unmap() == peer && r.TLS != nil && len(r.TLS.VerifiedChains) > 0
		if peer.IsValid() && !probe && !trusted {
			w.WriteHeader(403)
			return
		}
		for k, v := range r.Header {
			key := strings.ToLower(strings.ReplaceAll(k, "_", "-"))
			if key == "forwarded" || strings.HasPrefix(key, "x-forwarded") || key == "x-real-ip" {
				if !trusted || len(v) != 1 || !(key == "x-forwarded-proto" && v[0] == "https" || key == "x-forwarded-host" && strings.EqualFold(v[0], r.Host)) {
					w.WriteHeader(403)
					return
				}
				delete(r.Header, k)
			}
		}
		next.ServeHTTP(w, r)
	})
}
