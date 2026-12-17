package metadata

// Compressatorium client (Phase 5C). Compressatorium is an optional
// external service the operator runs themselves; it compresses disc
// images through shared volumes only (no upload, no GOD mode).
//
// Documented API used here:
//   GET    /health          {status, version}
//   GET    /api/version     {version}
//   GET    /api/tools       {available, unavailable}
//   POST   /api/jobs        {file_path, mode}  modes: xiso_rewrite, zar_compress
//   GET    /api/jobs/{id}   job status/progress/output path
//   DELETE /api/jobs/{id}   cancel
//   GET    /api/jobs/events SSE (not used; jobs are polled instead)
//
// Auth is a Bearer token (also sent as X-Compressatorium-Token for
// deployments configured for the header form). The host is
// operator-configured, so private/LAN addresses are allowed, but
// link-local/cloud-metadata, multicast and unspecified addresses are
// refused, DNS answers are pinned, redirects are refused entirely,
// and responses are size-capped with per-request timeouts. Errors
// never contain the URL, token or response body.

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Compressatorium is the external ZAR/XISO-rewrite provider client.
type Compressatorium struct {
	BaseURL string
	Token   string
	Timeout time.Duration // per request; default 15s
	// LookupIP is a test seam for DNS answers.
	LookupIP func(ctx context.Context, host string) ([]netip.Addr, error)
}

func (p *Compressatorium) Name() string { return "compressatorium" }

// CompressatoriumStatus is a connection-test result. Capabilities are
// conversion route ids ("iso-to-zar", "iso-to-xiso-external").
type CompressatoriumStatus struct {
	Version      string
	Capabilities []string
}

// CompressatoriumJob is one external job's normalized state.
type CompressatoriumJob struct {
	ID         string
	Status     string // queued, running, completed, failed, cancelled
	Progress   int    // 0-100, -1 unknown
	OutputPath string
}

func (p *Compressatorium) base() (*url.URL, error) {
	u, err := url.Parse(strings.TrimSuffix(strings.TrimSpace(p.BaseURL), "/"))
	if err != nil || u.Hostname() == "" || u.User != nil ||
		(u.Scheme != "http" && u.Scheme != "https") || u.RawQuery != "" || u.Fragment != "" {
		return nil, providerError(p.Name(), "config", KindUntrusted, "invalid Compressatorium base URL")
	}
	return u, nil
}

func (p *Compressatorium) timeout() time.Duration {
	if p.Timeout > 0 {
		return p.Timeout
	}
	return 15 * time.Second
}

// client builds an HTTP client pinned to validated DNS answers for
// the configured host only.
func (p *Compressatorium) client(base *url.URL) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			if !strings.EqualFold(host, base.Hostname()) {
				return nil, ErrUntrusted
			}
			addrs, err := p.resolve(ctx, host)
			if err != nil {
				return nil, err
			}
			var lastErr error
			for _, ip := range addrs {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12, ServerName: base.Hostname()},
		TLSHandshakeTimeout: 10 * time.Second,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   p.timeout(),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (p *Compressatorium) resolve(ctx context.Context, host string) ([]netip.Addr, error) {
	var addrs []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{ip.Unmap()}
	} else if p.LookupIP != nil {
		found, err := p.LookupIP(ctx, host)
		if err != nil {
			return nil, err
		}
		addrs = found
	} else {
		found, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, providerError(p.Name(), "dns", KindUnavailable, "dns lookup failed")
		}
		for _, a := range found {
			if ip, ok := netip.AddrFromSlice(a.IP); ok {
				addrs = append(addrs, ip.Unmap())
			}
		}
	}
	if len(addrs) == 0 {
		return nil, providerError(p.Name(), "dns", KindUnavailable, "dns lookup failed")
	}
	for _, ip := range addrs {
		if ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
			return nil, ErrUntrusted
		}
	}
	return addrs, nil
}

// do performs one request and returns the capped body. Only the
// configured host is contacted; redirects surface as errors.
func (p *Compressatorium) do(ctx context.Context, method, path string, payload any) ([]byte, error) {
	base, err := p.base()
	if err != nil {
		return nil, err
	}
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(encoded)
	}
	target := *base
	target.Path = strings.TrimSuffix(base.Path, "/") + path
	req, err := http.NewRequestWithContext(ctx, method, target.String(), body)
	if err != nil {
		return nil, providerError(p.Name(), "config", KindUntrusted, "invalid request")
	}
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if p.Token != "" {
		req.Header.Set("Authorization", "Bearer "+p.Token)
		req.Header.Set("X-Compressatorium-Token", p.Token)
	}
	resp, err := p.client(base).Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, context.DeadlineExceeded
		}
		if errors.Is(err, ErrUntrusted) {
			return nil, ErrUntrusted
		}
		return nil, providerError(p.Name(), "request", KindUnavailable, "request failed")
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil {
		return nil, providerError(p.Name(), "request", KindUnavailable, "response read failed")
	}
	if len(data) > 1<<20 {
		return nil, providerError(p.Name(), "request", KindMalformed, "response too large")
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, providerError(p.Name(), "request", KindAuth, "authentication failed")
	case resp.StatusCode == http.StatusNotFound:
		return nil, providerError(p.Name(), "request", KindNotFound, "not found")
	case resp.StatusCode >= 300:
		return nil, providerError(p.Name(), "request", KindUnavailable,
			fmt.Sprintf("unexpected status %d", resp.StatusCode))
	}
	return data, nil
}

// Test probes /health (falling back to /api/version) and /api/tools,
// mapping tool availability to route capabilities.
func (p *Compressatorium) Test(ctx context.Context) (CompressatoriumStatus, error) {
	status := CompressatoriumStatus{Capabilities: []string{}}
	health, err := p.do(ctx, http.MethodGet, "/health", nil)
	if err != nil {
		return status, err
	}
	var healthBody struct {
		Status  string `json:"status"`
		Version string `json:"version"`
	}
	if json.Unmarshal(health, &healthBody) == nil {
		status.Version = healthBody.Version
	}
	if status.Version == "" {
		if version, err := p.do(ctx, http.MethodGet, "/api/version", nil); err == nil {
			var versionBody struct {
				Version string `json:"version"`
			}
			if json.Unmarshal(version, &versionBody) == nil {
				status.Version = versionBody.Version
			}
		}
	}
	tools, err := p.do(ctx, http.MethodGet, "/api/tools", nil)
	if err != nil {
		return status, err
	}
	available, err := parseToolList(tools)
	if err != nil {
		return status, providerError(p.Name(), "tools", KindMalformed, "malformed tools response")
	}
	for _, tool := range available {
		switch tool {
		case "zar_compress", "zar":
			status.Capabilities = append(status.Capabilities, "iso-to-zar")
		case "xiso_rewrite", "xiso":
			status.Capabilities = append(status.Capabilities, "iso-to-xiso-external")
		}
	}
	return status, nil
}

// parseToolList accepts {"available":[...]} where entries are strings
// or objects with a name/id/mode field, plus a bare array form.
func parseToolList(data []byte) ([]string, error) {
	var wrapped struct {
		Available   []json.RawMessage `json:"available"`
		Unavailable []json.RawMessage `json:"unavailable"`
	}
	entries := []json.RawMessage{}
	if err := json.Unmarshal(data, &wrapped); err == nil && wrapped.Available != nil {
		entries = wrapped.Available
	} else if err := json.Unmarshal(data, &entries); err != nil {
		return nil, err
	}
	out := []string{}
	for _, entry := range entries {
		var name string
		if json.Unmarshal(entry, &name) == nil && name != "" {
			out = append(out, strings.ToLower(name))
			continue
		}
		var obj struct {
			Name string `json:"name"`
			ID   string `json:"id"`
			Mode string `json:"mode"`
		}
		if json.Unmarshal(entry, &obj) == nil {
			name = obj.Name
			if name == "" {
				name = obj.ID
			}
			if name == "" {
				name = obj.Mode
			}
			if name != "" {
				out = append(out, strings.ToLower(name))
			}
		}
	}
	return out, nil
}

// Submit starts an external job for a shared-volume file path.
func (p *Compressatorium) Submit(ctx context.Context, filePath, mode string) (string, error) {
	if mode != "zar_compress" && mode != "xiso_rewrite" {
		return "", providerError(p.Name(), "submit", KindUnsupportedMedia, "unsupported mode")
	}
	data, err := p.do(ctx, http.MethodPost, "/api/jobs", map[string]string{
		"file_path": filePath, "mode": mode,
	})
	if err != nil {
		return "", err
	}
	id := parseJobID(data)
	if id == "" {
		return "", providerError(p.Name(), "submit", KindMalformed, "job response had no id")
	}
	return id, nil
}

func parseJobID(data []byte) string {
	var body struct {
		ID    json.RawMessage `json:"id"`
		JobID json.RawMessage `json:"job_id"`
	}
	if json.Unmarshal(data, &body) != nil {
		return ""
	}
	for _, raw := range []json.RawMessage{body.ID, body.JobID} {
		if len(raw) == 0 {
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) == nil && s != "" {
			return s
		}
		var n int64
		if json.Unmarshal(raw, &n) == nil && n != 0 {
			return strconv.FormatInt(n, 10)
		}
	}
	return ""
}

// Poll reads one external job's state.
func (p *Compressatorium) Poll(ctx context.Context, jobID string) (CompressatoriumJob, error) {
	data, err := p.do(ctx, http.MethodGet, "/api/jobs/"+url.PathEscape(jobID), nil)
	if err != nil {
		return CompressatoriumJob{}, err
	}
	var body struct {
		Status     string          `json:"status"`
		State      string          `json:"state"`
		Progress   *float64        `json:"progress"`
		Percent    *float64        `json:"percent"`
		OutputPath string          `json:"output_path"`
		ResultPath string          `json:"result_path"`
		Output     string          `json:"output"`
		Result     json.RawMessage `json:"result"`
	}
	if json.Unmarshal(data, &body) != nil {
		return CompressatoriumJob{}, providerError(p.Name(), "poll", KindMalformed, "malformed job response")
	}
	job := CompressatoriumJob{ID: jobID, Progress: -1, OutputPath: body.OutputPath}
	if job.OutputPath == "" {
		job.OutputPath = body.ResultPath
	}
	if job.OutputPath == "" {
		job.OutputPath = body.Output
	}
	if job.OutputPath == "" && len(body.Result) > 0 {
		var result struct {
			OutputPath string `json:"output_path"`
			FilePath   string `json:"file_path"`
			Path       string `json:"path"`
		}
		if json.Unmarshal(body.Result, &result) == nil {
			job.OutputPath = result.OutputPath
			if job.OutputPath == "" {
				job.OutputPath = result.FilePath
			}
			if job.OutputPath == "" {
				job.OutputPath = result.Path
			}
		}
	}
	rawStatus := body.Status
	if rawStatus == "" {
		rawStatus = body.State
	}
	job.Status = normalizeCompressatoriumStatus(rawStatus)
	progress := body.Progress
	if progress == nil {
		progress = body.Percent
	}
	if progress != nil {
		value := *progress
		if value >= 0 && value <= 1 {
			value *= 100
		}
		job.Progress = int(value)
		if job.Progress < 0 {
			job.Progress = 0
		}
		if job.Progress > 100 {
			job.Progress = 100
		}
	}
	if job.Status == "completed" && job.Progress < 0 {
		job.Progress = 100
	}
	return job, nil
}

func normalizeCompressatoriumStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "queued", "pending", "waiting", "created":
		return "queued"
	case "running", "processing", "active", "in_progress", "converting":
		return "running"
	case "completed", "complete", "done", "success", "succeeded", "finished":
		return "completed"
	case "failed", "failure", "error", "errored":
		return "failed"
	case "cancelled", "canceled", "aborted":
		return "cancelled"
	default:
		// Unknown states are treated as still running so a new
		// upstream status cannot silently kill a conversion; the
		// operator can cancel.
		return "running"
	}
}

// Cancel deletes (cancels) an external job. A missing job is already
// cancelled as far as the caller is concerned.
func (p *Compressatorium) Cancel(ctx context.Context, jobID string) error {
	_, err := p.do(ctx, http.MethodDelete, "/api/jobs/"+url.PathEscape(jobID), nil)
	if err != nil && KindOf(err) == KindNotFound {
		return nil
	}
	return err
}
