//go:build linux

package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"testing"
	"time"
)

func TestProxyBoundary(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Forwarded-Proto") != "" {
			t.Error("forwarded value leaked")
		}
		w.WriteHeader(204)
	})
	for _, tc := range []struct {
		proxy, verified             bool
		remote, path, header, value string
		want                        int
	}{
		{false, false, "127.0.0.1", "/", "", "", 204},
		{false, false, "127.0.0.1", "/", "X-Forwarded-For", "client", 403},
		{true, false, "192.0.2.1", "/", "", "", 403},
		{true, true, "192.0.2.2", "/", "", "", 403},
		{true, true, "192.0.2.1", "/", "X-Forwarded-Proto", "https", 204},
		{true, true, "192.0.2.1", "/", "X-Forwarded-Host", "evil.invalid", 403},
		{true, true, "192.0.2.1", "/", "Forwarded", "proto=http", 403},
		{true, true, "192.0.2.1", "/", "X_Forwarded_For", "client", 403},
		{true, true, "192.0.2.1", "/", "X-Forwarded-Proto", "http", 403},
		{true, false, "127.0.0.1", "/healthz", "", "", 204},
		{true, false, "127.0.0.1", "/api/v1/dashboard", "", "", 403},
	} {
		var peer netip.Addr
		if tc.proxy {
			peer = netip.MustParseAddr("192.0.2.1")
		}
		r := httptest.NewRequest("GET", "https://nas.test"+tc.path, nil)
		r.RemoteAddr = tc.remote + ":5555"
		if tc.verified {
			r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{}}}}
		}
		if tc.header != "" {
			r.Header.Set(tc.header, tc.value)
		}
		w := httptest.NewRecorder()
		boundary(next, peer).ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("%+v got %d", tc, w.Code)
		}
	}
}

func TestProxyMutualTLS(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	ca := t.TempDir() + "/proxy-ca.crt"
	if err = os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
	roots, err := loadCA(ca)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewUnstartedServer(boundary(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }), netip.MustParseAddr("127.0.0.1")))
	ts.TLS = &tls.Config{ClientAuth: tls.VerifyClientCertIfGiven, ClientCAs: roots, MinVersion: tls.VersionTLS12}
	ts.StartTLS()
	defer ts.Close()
	for _, verified := range []bool{false, true} {
		tr := ts.Client().Transport.(*http.Transport).Clone()
		want := 403
		if verified {
			tr.TLSClientConfig.Certificates = []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}}
			want = 204
		}
		resp, err := (&http.Client{Transport: tr}).Get(ts.URL + "/api/v1/dashboard")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		tr.CloseIdleConnections()
		if resp.StatusCode != want {
			t.Fatal(resp.StatusCode)
		}
	}
}
