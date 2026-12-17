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
	"strings"
)

var (
	ErrNotFound  = errors.New("metadata: no provider result")
	ErrDisabled  = errors.New("metadata: provider disabled")
	ErrUntrusted = errors.New("metadata: untrusted destination")
	ErrMalformed = errors.New("metadata: malformed provider response")
	ErrUpstream  = errors.New("metadata: provider request failed")
)

type Query struct {
	TitleID string // authoritative 8-hex Title ID
	Name    string // cleaned scanned name, for search-based providers
}

type ArtworkCandidate struct {
	Kind        string // cover, background, banner, icon
	URL         string
	ProviderRef string // opaque, credential-free reference for provenance
}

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
}

type Provider interface {
	Name() string
	Lookup(ctx context.Context, q Query) (Result, error)
	FetchArtwork(ctx context.Context, c ArtworkCandidate) ([]byte, error)
	Test(ctx context.Context) error
}

const userAgent = "GODsend-360-Enhanced/0.5 (NAS library; +https://github.com/MohamedZER0/GODsend-360-Enhanced)"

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
