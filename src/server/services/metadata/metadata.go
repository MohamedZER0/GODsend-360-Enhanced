// Package metadata implements the optional, disabled-by-default Phase 5A
// metadata/artwork providers. Providers only run on explicit operator
// action; nothing here is contacted during scans or page loads. All network
// access goes through Fetcher, which enforces per-provider host allowlists
// and destination restrictions. Credentials are sent only as headers to the
// configured provider host and never appear in URLs, errors or logs.
package metadata

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Sentinel errors. Every error returned by this package wraps exactly one
// of these (usually via *ProviderError), so errors.Is keeps working for
// existing callers while KindOf exposes a stable machine-readable kind the
// API layer can surface verbatim.
var (
	ErrNotFound         = errors.New("metadata: no provider result")
	ErrDisabled         = errors.New("metadata: provider disabled")
	ErrUntrusted        = errors.New("metadata: untrusted destination")
	ErrMalformed        = errors.New("metadata: malformed provider response")
	ErrUpstream         = errors.New("metadata: provider request failed")
	ErrAuth             = errors.New("metadata: provider authentication failed")
	ErrUnsupportedMedia = errors.New("metadata: unsupported artwork format")
)

// ErrUnavailable is the preferred name for ErrUpstream: the provider could
// not be reached or answered with a transient failure (network error,
// timeout, HTTP 429/5xx, connection reset). It is distinct from
// ErrNotFound (the provider answered and has no such title) and from
// ErrMalformed (the provider answered with an unparseable body).
var ErrUnavailable = ErrUpstream

// ErrorKind is a stable, sanitized classification of a provider failure.
// The string values are safe to expose through the API unchanged.
type ErrorKind string

const (
	KindNotFound         ErrorKind = "not_found"
	KindUnavailable      ErrorKind = "provider_unavailable"
	KindMalformed        ErrorKind = "malformed_response"
	KindUntrusted        ErrorKind = "untrusted_destination"
	KindDisabled         ErrorKind = "provider_disabled"
	KindAuth             ErrorKind = "auth_failed"
	KindUnsupportedMedia ErrorKind = "unsupported_media"
	KindUnknown          ErrorKind = "provider_error"
)

// String returns the stable wire value.
func (k ErrorKind) String() string { return string(k) }

func sentinelForKind(kind ErrorKind) error {
	switch kind {
	case KindNotFound:
		return ErrNotFound
	case KindUnavailable:
		return ErrUnavailable
	case KindMalformed:
		return ErrMalformed
	case KindUntrusted:
		return ErrUntrusted
	case KindDisabled:
		return ErrDisabled
	case KindAuth:
		return ErrAuth
	case KindUnsupportedMedia:
		return ErrUnsupportedMedia
	}
	return ErrUpstream
}

// ProviderError is the typed error returned by providers and Fetcher.
// It never contains URLs with queries, headers or credentials: Detail is a
// short sanitized phrase (host name, HTTP status, or a fixed code).
type ProviderError struct {
	Kind       ErrorKind
	Provider   string // provider name, when known ("xboxunity", "xbox-cdn", "romm")
	Op         string // operation code, e.g. "covers", "catalog", "search", "artwork"
	Status     int    // HTTP status, when the failure came from a response
	Detail     string // sanitized detail, safe to log/surface
	RetryAfter time.Duration
}

func (e *ProviderError) Error() string {
	msg := fmt.Sprintf("metadata: %s", e.Kind)
	if e.Provider != "" {
		msg += " (" + e.Provider
		if e.Op != "" {
			msg += "/" + e.Op
		}
		msg += ")"
	}
	if e.Status != 0 {
		msg += fmt.Sprintf(" http %d", e.Status)
	}
	if e.Detail != "" {
		msg += ": " + e.Detail
	}
	return msg
}

// Unwrap returns the sentinel for the kind, so errors.Is(err, ErrNotFound)
// and friends keep working.
func (e *ProviderError) Unwrap() error { return sentinelForKind(e.Kind) }

// KindOf classifies any error from this package. It returns "" for nil.
func KindOf(err error) ErrorKind {
	if err == nil {
		return ""
	}
	var pe *ProviderError
	if errors.As(err, &pe) {
		return pe.Kind
	}
	switch {
	case errors.Is(err, ErrNotFound):
		return KindNotFound
	case errors.Is(err, ErrAuth):
		return KindAuth
	case errors.Is(err, ErrUnsupportedMedia):
		return KindUnsupportedMedia
	case errors.Is(err, ErrMalformed):
		return KindMalformed
	case errors.Is(err, ErrUntrusted):
		return KindUntrusted
	case errors.Is(err, ErrDisabled):
		return KindDisabled
	case errors.Is(err, ErrUpstream):
		return KindUnavailable
	}
	return KindUnknown
}

func providerError(provider, op string, kind ErrorKind, detail string) *ProviderError {
	return &ProviderError{Kind: kind, Provider: provider, Op: op, Detail: detail}
}

// withProvider annotates a Fetcher error with the provider/op that caused
// it, preserving kind, status and retry hint.
func withProvider(err error, provider, op string) error {
	if err == nil {
		return nil
	}
	var pe *ProviderError
	if errors.As(err, &pe) {
		clone := *pe
		if clone.Provider == "" {
			clone.Provider = provider
		}
		if clone.Op == "" {
			clone.Op = op
		}
		return &clone
	}
	return &ProviderError{Kind: KindOf(err), Provider: provider, Op: op}
}

type Query struct {
	TitleID string // authoritative 8-hex Title ID
	Name    string // cleaned scanned name, for search-based providers
}

type ArtworkCandidate struct {
	Kind        string // cover, background, banner, icon
	URL         string
	ProviderRef string // opaque, credential-free reference for provenance
	// External marks artwork hosted outside the provider's own host
	// (RomM url_cover). It is only ever produced when the operator opted
	// in (RomM.AllowExternalArtwork) and is fetched without credentials.
	External bool
}

// Warning codes carried in Result.Warnings. Stable strings, safe to
// surface through the API.
const (
	WarnTitleLookupFailed = "title_lookup_failed" // canonical-title request failed; artwork still returned
	WarnCoversFailed      = "covers_failed"       // artwork request failed; metadata still returned
	WarnCatalogFailed     = "catalog_failed"      // Xbox CDN catalog query failed; direct cover still returned
	WarnCatalogBackoff    = "catalog_backoff"     // catalog query skipped due to failure backoff
	WarnNoArtwork         = "no_artwork"          // metadata found but no usable artwork candidate
	WarnExternalSkipped   = "external_artwork_skipped"
	WarnAmbiguous         = "ambiguous_match"
)

type Result struct {
	CanonicalTitle string
	Description    string
	Publisher      string
	Developer      string
	ReleaseDate    string
	Region         string
	Edition        string
	ProviderRef    string
	Artwork        []ArtworkCandidate
	// Partial is true when the provider answered but part of the result
	// is missing: a sub-request failed, no artwork was available, or only
	// a direct artwork candidate could be produced. A partial result is
	// still returned with a nil error so callers can store what exists,
	// but it must not be reported as a complete success.
	Partial bool
	// Warnings holds sanitized warning codes (see Warn* constants)
	// explaining why the result is partial.
	Warnings []string
}

func (r *Result) warn(code string) {
	r.Partial = true
	for _, w := range r.Warnings {
		if w == code {
			return
		}
	}
	r.Warnings = append(r.Warnings, code)
}

// HasMetadata reports whether the result carries any canonical metadata.
func (r Result) HasMetadata() bool {
	return r.CanonicalTitle != "" || r.Description != "" || r.Publisher != "" ||
		r.Developer != "" || r.ReleaseDate != ""
}

type Provider interface {
	Name() string
	Lookup(ctx context.Context, q Query) (Result, error)
	FetchArtwork(ctx context.Context, c ArtworkCandidate) ([]byte, error)
	Test(ctx context.Context) error
}

// HealthStatus summarises a provider's last known state.
type HealthStatus string

const (
	HealthUnknown      HealthStatus = "unknown"     // not contacted yet in this process
	HealthOK           HealthStatus = "ok"          // last operation succeeded
	HealthDegraded     HealthStatus = "degraded"    // reachable but partially broken / legacy
	HealthUnavailable  HealthStatus = "unavailable" // last operation failed; backing off
	HealthDiscontinued HealthStatus = "discontinued"
)

// Health is a snapshot of provider state for display in settings UIs.
type Health struct {
	Status     HealthStatus
	Detail     string // sanitized human-readable note
	Legacy     bool   // upstream is a frozen/legacy service
	CheckedAt  time.Time
	RetryAfter time.Duration // remaining failure backoff, if any
}

// HealthReporter is implemented by providers that track their own state.
type HealthReporter interface {
	Health() Health
}

const userAgent = "GODsend-360-Enhanced/0.6 (NAS library; +https://github.com/MohamedZER0/GODsend-360-Enhanced)"

func normalizeName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func validTitleID(s string) bool {
	if len(s) != 8 {
		return false
	}
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'A' && r <= 'F' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return !strings.EqualFold(s, "00000000") && !strings.EqualFold(s, "FFFFFFFF")
}
