package metadata

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Fetcher is an SSRF-hardened HTTP client for provider traffic.
//
//   - Only allowlisted hosts may be contacted (exact host, or "*.example.com"
//     for subdomains). Redirects are revalidated hop by hop, capped, and
//     credentials are stripped when the host changes.
//   - DNS answers are checked and the connection is pinned to a validated
//     address, so a rebinding answer cannot redirect the dial elsewhere.
//   - Public providers (AllowPrivate=false) may only reach public addresses
//     over HTTPS on the default port. Operator-configured LAN providers
//     (RomM) may reach private addresses and custom ports, but never
//     link-local/cloud-metadata, multicast or unspecified addresses.
type Fetcher struct {
	AllowedHosts []string
	AllowPrivate bool
	AllowHTTP    bool // LAN providers and tests only
	// AllowHTTPHosts lists exact hosts that may be contacted over plain
	// HTTP even when AllowHTTP is false. This exists for legacy artwork
	// hosts that serve no TLS at all (download.xbox.com answers port 443
	// with plain HTTP). Host allowlisting, public-address pinning and
	// the default-port rule still apply, and no credentials are ever
	// sent to such hosts by the providers.
	AllowHTTPHosts []string
	Timeout        time.Duration
	// LookupIP and Dial are seams for tests with synthetic servers.
	LookupIP func(ctx context.Context, host string) ([]netip.Addr, error)
	Dial     func(ctx context.Context, network, address string) (net.Conn, error)
}

func (f *Fetcher) hostAllowed(host string) bool {
	host = strings.ToLower(host)
	for _, allowed := range f.AllowedHosts {
		allowed = strings.ToLower(allowed)
		if strings.HasPrefix(allowed, "*.") {
			if strings.HasSuffix(host, allowed[1:]) && host != allowed[2:] {
				return true
			}
		} else if host == allowed {
			return true
		}
	}
	return false
}

func (f *Fetcher) httpAllowed(host string) bool {
	if f.AllowHTTP {
		return true
	}
	for _, allowed := range f.AllowHTTPHosts {
		if strings.EqualFold(host, allowed) {
			return true
		}
	}
	return false
}

func (f *Fetcher) validateURL(u *url.URL) error {
	if u.User != nil || u.Hostname() == "" {
		return ErrUntrusted
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !f.httpAllowed(u.Hostname()) {
			return ErrUntrusted
		}
	default:
		return ErrUntrusted
	}
	if !f.hostAllowed(u.Hostname()) {
		return ErrUntrusted
	}
	if !f.AllowPrivate {
		// Public providers only ever use the scheme's default port.
		want := "443"
		if u.Scheme == "http" {
			want = "80"
		}
		if port := u.Port(); port != "" && port != want {
			return ErrUntrusted
		}
	}
	return nil
}

func (f *Fetcher) resolve(ctx context.Context, host string) ([]netip.Addr, error) {
	var addrs []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{ip.Unmap()}
	} else {
		lookup := f.LookupIP
		if lookup == nil {
			lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
				found, err := net.DefaultResolver.LookupIPAddr(ctx, host)
				if err != nil {
					return nil, err
				}
				out := make([]netip.Addr, 0, len(found))
				for _, a := range found {
					if ip, ok := netip.AddrFromSlice(a.IP); ok {
						out = append(out, ip.Unmap())
					}
				}
				return out, nil
			}
		}
		var err error
		addrs, err = lookup(ctx, host)
		if err != nil || len(addrs) == 0 {
			return nil, &ProviderError{Kind: KindUnavailable, Detail: "dns lookup failed for " + host}
		}
	}
	for _, ip := range addrs {
		if ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
			return nil, ErrUntrusted
		}
		if !f.AllowPrivate && (ip.IsPrivate() || ip.IsLoopback()) {
			return nil, ErrUntrusted
		}
	}
	return addrs, nil
}

// FetchResult describes a streamed response. Filename is the raw
// Content-Disposition filename when present (callers must sanitize it
// before using it as a path); SourceHost is the final host after
// redirects. SHA256 is the hex digest of the body as streamed.
type FetchResult struct {
	ContentType string
	Filename    string
	SourceHost  string
	Bytes       int64
	SHA256      string
}

// Fetch GETs rawURL with the given headers, returning at most maxBytes.
// Errors never contain the URL query, headers or credentials. Timeout
// bounds the whole request.
func (f *Fetcher) Fetch(ctx context.Context, rawURL string, headers http.Header, maxBytes int64) ([]byte, string, error) {
	timeout := f.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	body, result, err := f.fetch(ctx, rawURL, headers, maxBytes, nil, nil, timeout)
	return body, result.ContentType, err
}

// FetchTo streams rawURL to w, hashing while copying and enforcing
// maxBytes during the copy (a partial body may already be written when
// an error returns; callers discard it). Timeout bounds the wait for
// response headers and any idle gap between body chunks, not the total
// transfer, so large downloads on slow links still complete; a stalled
// body is aborted. Progress, when set, is called after each chunk with
// bytes so far and the declared total (0 when undeclared).
func (f *Fetcher) FetchTo(ctx context.Context, rawURL string, headers http.Header, maxBytes int64, w io.Writer, progress func(done, total int64)) (FetchResult, error) {
	timeout := f.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	_, result, err := f.fetch(ctx, rawURL, headers, maxBytes, w, progress, timeout)
	return result, err
}

func (f *Fetcher) fetch(ctx context.Context, rawURL string, headers http.Header, maxBytes int64, w io.Writer, progress func(done, total int64), timeout time.Duration) ([]byte, FetchResult, error) {
	stream := w != nil
	var buf bytes.Buffer
	if !stream {
		w = &buf
	}
	current := rawURL
	for hop := 0; hop <= 3; hop++ {
		u, err := url.Parse(current)
		if err != nil {
			return nil, FetchResult{}, ErrUntrusted
		}
		if err := f.validateURL(u); err != nil {
			return nil, FetchResult{}, err
		}
		resp, location, err := f.doOnce(ctx, u, headers, timeout)
		if err != nil {
			return nil, FetchResult{}, err
		}
		if location != "" {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
			next, err := u.Parse(location)
			if err != nil {
				return nil, FetchResult{}, ErrUntrusted
			}
			if !strings.EqualFold(next.Hostname(), u.Hostname()) {
				// Never forward credentials to a different host.
				headers = headers.Clone()
				headers.Del("Authorization")
				headers.Del("Cookie")
			}
			current = next.String()
			continue
		}
		result := FetchResult{
			ContentType: resp.Header.Get("Content-Type"),
			Filename:    dispositionFilename(resp.Header.Get("Content-Disposition")),
			SourceHost:  u.Hostname(),
		}
		err = copyBody(ctx, resp, u.Hostname(), maxBytes, w, progress, timeout, stream, &result)
		resp.Body.Close()
		if err != nil {
			return nil, FetchResult{}, err
		}
		if stream {
			return nil, result, nil
		}
		return buf.Bytes(), result, nil
	}
	return nil, FetchResult{}, ErrUntrusted // too many redirects
}

func dispositionFilename(header string) string {
	if header == "" {
		return ""
	}
	_, params, err := mime.ParseMediaType(header)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(params["filename"])
}

// copyBody streams resp.Body to w with hashing, size enforcement and
// (for FetchTo) an idle-gap watchdog. Parent-context cancellation is
// returned as-is so callers can tell pause/cancel from provider failure.
func copyBody(ctx context.Context, resp *http.Response, host string, maxBytes int64, w io.Writer, progress func(done, total int64), idle time.Duration, stream bool, result *FetchResult) error {
	body := resp.Body
	var timer *time.Timer
	var stalled atomic.Bool
	if stream {
		// Closing the body aborts a stalled read; parent-context
		// cancellation is still observed through ctx below.
		timer = time.AfterFunc(idle, func() {
			stalled.Store(true)
			body.Close()
		})
		defer timer.Stop()
	}
	hash := sha256.New()
	total := resp.ContentLength
	if total < 0 {
		total = 0
	}
	chunk := make([]byte, 64<<10)
	for {
		n, readErr := body.Read(chunk)
		if n > 0 {
			if timer != nil {
				timer.Reset(idle)
			}
			result.Bytes += int64(n)
			if result.Bytes > maxBytes {
				return &ProviderError{Kind: KindMalformed, Detail: "response from " + host + " exceeds size limit"}
			}
			hash.Write(chunk[:n])
			if _, err := w.Write(chunk[:n]); err != nil {
				return err
			}
			if progress != nil {
				progress(result.Bytes, total)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			if stalled.Load() {
				return &ProviderError{Kind: KindUnavailable, Detail: "download from " + host + " stalled"}
			}
			return &ProviderError{Kind: KindUnavailable, Detail: "reading response from " + host + " failed"}
		}
	}
	result.SHA256 = fmt.Sprintf("%x", hash.Sum(nil))
	return nil
}

func (f *Fetcher) doOnce(ctx context.Context, u *url.URL, headers http.Header, timeout time.Duration) (*http.Response, string, error) {
	addrs, err := f.resolve(ctx, u.Hostname())
	if err != nil {
		return nil, "", err
	}
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	dial := f.Dial
	if dial == nil {
		d := &net.Dialer{Timeout: 10 * time.Second}
		dial = d.DialContext
	}
	headerTimeout := max(15*time.Second, timeout)
	transport := &http.Transport{
		Proxy:                 nil, // provider traffic never uses ambient proxies
		DisableKeepAlives:     true,
		ResponseHeaderTimeout: headerTimeout,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12, ServerName: u.Hostname()},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var lastErr error
			for _, ip := range addrs {
				conn, err := dial(ctx, "tcp", net.JoinHostPort(ip.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, "", ErrUntrusted
	}
	// Plain-HTTP legacy hosts never receive credentials, even if a
	// caller mistakenly attached them.
	if u.Scheme == "http" && !f.AllowHTTP {
		headers = headers.Clone()
		headers.Del("Authorization")
		headers.Del("Cookie")
	}
	req.Header.Set("User-Agent", userAgent)
	for k, values := range headers {
		for _, v := range values {
			req.Header.Add(k, v)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, "", ctxErr
		}
		return nil, "", &ProviderError{Kind: KindUnavailable, Detail: "request to " + u.Hostname() + " failed"}
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		location := resp.Header.Get("Location")
		if location == "" {
			resp.Body.Close()
			return nil, "", ErrUpstream
		}
		return resp, location, nil
	}
	if resp.StatusCode != http.StatusOK {
		err := statusError(u.Hostname(), resp)
		resp.Body.Close()
		return nil, "", err
	}
	return resp, "", nil
}

// statusError maps an HTTP status to a typed provider error:
// 404 is a definitive "not there", 401/403 is an auth failure, and
// 429/5xx/other statuses are transient unavailability. The distinction
// matters: a missing cover must not mark a provider down, and an auth
// failure must not be retried as if it were a network blip.
func statusError(host string, resp *http.Response) error {
	kind := KindUnavailable
	switch {
	case resp.StatusCode == http.StatusNotFound:
		kind = KindNotFound
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		kind = KindAuth
	}
	err := &ProviderError{Kind: kind, Status: resp.StatusCode, Detail: host}
	if secs, convErr := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); convErr == nil && secs > 0 {
		err.RetryAfter = time.Duration(secs) * time.Second
	}
	return err
}
