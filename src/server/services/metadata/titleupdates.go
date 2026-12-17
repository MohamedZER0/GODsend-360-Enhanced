package metadata

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Phase 5B title-update providers. Providers are opt-in (enforced by the
// caller), contacted only on explicit check/download actions, and never
// install or activate anything: they list candidates and stream package
// bytes to a writer the caller stages under /downloads. Candidate refs
// are opaque provider identifiers; URLs are never persisted or returned
// and no credentials are ever sent to these providers.
//
// An official-source provider (e.g. a first-party Xbox update service)
// is deliberately interface-only/deferred: no such source was verified
// live, so none is implemented or contacted.

const (
	// XboxUnity answers title-update requests after a roughly 11s
	// fixed delay (live-verified 2026-12-17), so TU requests need a
	// much longer header/idle timeout than artwork fetches.
	titleUpdateTimeout = 60 * time.Second
	maxTUCandidates    = 500
)

// TUCandidate is one discovered title update. Zero/empty fields mean
// the provider does not know them before download (notably Internet
// Archive candidates, whose identity is only confirmed by validating
// the downloaded package header).
type TUCandidate struct {
	Ref         string // opaque provider identifier, never a URL
	TitleID     string
	MediaID     string // 8-hex, "" when unknown
	BaseVersion uint32
	TUNumber    uint32
	RawVersion  uint32 // provider-reported version (XboxUnity: TU number)
	Name        string
	Size        int64  // bytes, 0 when unknown
	ContentID   string // 40-hex package ContentID, "" when unknown
	Filename    string // suggested staging filename, "" when unknown
	SourceHost  string
}

// TitleUpdateProvider lists and streams title updates for one title.
type TitleUpdateProvider interface {
	Name() string
	ListTitleUpdates(ctx context.Context, titleID string) ([]TUCandidate, error)
	FetchTitleUpdate(ctx context.Context, cand TUCandidate, maxBytes int64, w io.Writer, progress func(done, total int64)) (FetchResult, error)
}

var (
	hex8       = regexp.MustCompile(`^[0-9A-Fa-f]{8}$`)
	hex40      = regexp.MustCompile(`^[0-9A-Fa-f]{40}$`)
	digitsOnly = regexp.MustCompile(`^[0-9]{1,18}$`)
	// ArchiveItemID is the operator allowlist identifier shape for
	// Internet Archive items.
	ArchiveItemID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	tuFileName    = regexp.MustCompile(`(?i)^tu[_0-9]`)
	hexToken      = regexp.MustCompile(`(?i)[0-9a-f]{8}`)
)

// flexString accepts a JSON string, number or null as a trimmed string.
type flexString string

func (f *flexString) UnmarshalJSON(data []byte) error {
	raw := strings.TrimSpace(string(data))
	if raw == "null" {
		*f = ""
		return nil
	}
	if strings.HasPrefix(raw, `"`) {
		var s string
		if json.Unmarshal(data, &s) != nil {
			*f = ""
			return nil
		}
		*f = flexString(strings.TrimSpace(s))
		return nil
	}
	*f = flexString(raw)
	return nil
}

func (f flexString) uint32(base int) uint32 {
	n, err := strconv.ParseUint(strings.TrimSpace(string(f)), base, 32)
	if err != nil {
		return 0
	}
	return uint32(n)
}

func cleanTUName(s string) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s))
	if len(s) > 256 {
		s = strings.TrimSpace(s[:256])
	}
	return s
}

// ---- XboxUnity title updates ---------------------------------------------
// Live-verified 2026-12-17:
//   - GET https://xboxunity.net/Resources/Lib/TitleUpdateInfo.php?titleid=
//     <TITLEID> -> {"Type":1,"MediaIDS":[{"MediaID":"05C7492A","Count":19,
//     "Updates":[{"TitleUpdateID":"23768","Version":"18","hash":"<40 hex>",
//     "Size":"88028","UploadDate":"2014-06-05 00:00:00",
//     "Name":"COD: Black Ops II","BaseVersion":"00000002"}]}]}. Every leaf
//     except Type/Count is a string. Version is the TU number (decimal),
//     BaseVersion is 8-hex, Size is KiB exactly (x1024 = download
//     Content-Length) and hash is the package ContentID (header SHA1 at
//     0x32C), not a whole-file hash. Type 2 with empty Updates means no
//     updates / unknown title, not an error. Each request takes ~11s, so
//     checks are sequential and results are cached by the caller.
//   - GET https://xboxunity.net/Resources/Lib/TitleUpdate.php?tuid=<id>
//     -> application/force-download with Content-Disposition filename
//     tu00000002_00000000 (preserved verbatim by the caller after path
//     sanitization), no Range support, no authentication. Pausing a
//     download therefore restarts it from scratch.

func (p *XboxUnity) tuFetcher() *Fetcher {
	f := p.fetcher()
	clone := *f
	if clone.Timeout < 45*time.Second {
		clone.Timeout = titleUpdateTimeout
	}
	return &clone
}

type xboxUnityTUInfo struct {
	Type     flexString `json:"Type"`
	MediaIDS []struct {
		MediaID flexString `json:"MediaID"`
		Count   flexString `json:"Count"`
		Updates []struct {
			TitleUpdateID flexString `json:"TitleUpdateID"`
			Version       flexString `json:"Version"`
			Hash          flexString `json:"hash"`
			Size          flexString `json:"Size"`
			Name          flexString `json:"Name"`
			BaseVersion   flexString `json:"BaseVersion"`
		} `json:"Updates"`
	} `json:"MediaIDS"`
}

func (p *XboxUnity) ListTitleUpdates(ctx context.Context, titleID string) ([]TUCandidate, error) {
	if !validTitleID(titleID) {
		return nil, providerError(p.Name(), "title-updates", KindNotFound, "invalid title id")
	}
	titleID = strings.ToUpper(titleID)
	if p.tuHealth.inBackoff(time.Now()) {
		return nil, providerError(p.Name(), "title-updates", KindUnavailable, "backing off after failures")
	}
	body, _, err := p.tuFetcher().Fetch(ctx,
		p.base()+"/Resources/Lib/TitleUpdateInfo.php?titleid="+url.QueryEscape(titleID),
		jsonHeaders(), maxJSONBytes)
	if err != nil {
		if ctx.Err() == nil {
			p.tuHealth.recordFailure(KindOf(err).String(), time.Now())
		}
		return nil, withProvider(err, p.Name(), "title-updates")
	}
	var info xboxUnityTUInfo
	if json.Unmarshal(body, &info) != nil {
		p.tuHealth.recordFailure(KindMalformed.String(), time.Now())
		return nil, providerError(p.Name(), "title-updates", KindMalformed, "title update info is not the expected JSON")
	}
	out := []TUCandidate{}
	seen := map[string]bool{}
	for _, media := range info.MediaIDS {
		mediaID := strings.ToUpper(strings.TrimSpace(string(media.MediaID)))
		if !hex8.MatchString(mediaID) {
			mediaID = ""
		}
		for _, up := range media.Updates {
			ref := strings.TrimSpace(string(up.TitleUpdateID))
			if !digitsOnly.MatchString(ref) || seen[ref] {
				continue
			}
			seen[ref] = true
			cand := TUCandidate{
				Ref: ref, TitleID: titleID, MediaID: mediaID,
				BaseVersion: up.BaseVersion.uint32(16),
				TUNumber:    up.Version.uint32(10),
				Name:        cleanTUName(string(up.Name)),
				SourceHost:  "xboxunity.net",
			}
			cand.RawVersion = cand.TUNumber
			if kib, err := strconv.ParseInt(strings.TrimSpace(string(up.Size)), 10, 64); err == nil && kib > 0 && kib <= (2<<30)/1024 {
				cand.Size = kib * 1024
			}
			if hash := strings.ToUpper(strings.TrimSpace(string(up.Hash))); hex40.MatchString(hash) {
				cand.ContentID = hash
			}
			out = append(out, cand)
			if len(out) >= maxTUCandidates {
				p.tuHealth.recordSuccess("")
				return out, nil
			}
		}
	}
	// Type 2 / empty Updates is a definitive "no updates", not a failure.
	p.tuHealth.recordSuccess("")
	return out, nil
}

func (p *XboxUnity) FetchTitleUpdate(ctx context.Context, cand TUCandidate, maxBytes int64, w io.Writer, progress func(done, total int64)) (FetchResult, error) {
	if !digitsOnly.MatchString(cand.Ref) {
		return FetchResult{}, providerError(p.Name(), "title-update-download", KindNotFound, "invalid title update reference")
	}
	if p.tuHealth.inBackoff(time.Now()) {
		return FetchResult{}, providerError(p.Name(), "title-update-download", KindUnavailable, "backing off after failures")
	}
	headers := http.Header{}
	headers.Set("Accept", "application/octet-stream")
	result, err := p.tuFetcher().FetchTo(ctx,
		p.base()+"/Resources/Lib/TitleUpdate.php?tuid="+url.QueryEscape(cand.Ref),
		headers, maxBytes, w, progress)
	if err != nil {
		if ctx.Err() == nil {
			p.tuHealth.recordFailure(KindOf(err).String(), time.Now())
		}
		return FetchResult{}, withProvider(err, p.Name(), "title-update-download")
	}
	p.tuHealth.recordSuccess("")
	return result, nil
}

// ---- Internet Archive title updates --------------------------------------
// Only operator-allowlisted item identifiers are ever contacted, with no
// credentials. Live shape: GET https://archive.org/metadata/<id> returns
// JSON; an unknown id returns 200 {}. files[] entries carry name, source,
// format, size, md5, sha1 and private:"true" for private files;
// metadata["access-restricted-item"]=="true" marks a gated item.
// Downloads GET https://archive.org/download/<id>/<file> redirect to
// *.archive.org hosts. Fail closed: restricted items and private files
// are skipped entirely (no authentication bypass is attempted).
//
// A candidate is only listed for a title when its item path or filename
// encodes that Title ID (an 8-hex path segment/token, as in
// <TITLEID>/000B0000/tu00000002_00000000); unencoded files cannot be
// attributed to a game and are not guessed at. Media ID and TU number
// are usually unknown until the downloaded header is validated, so
// compatibility is unknown before download unless the path also encodes
// a Media ID. The tu<base-version>_... filename encodes the base
// version in hex when present.

type InternetArchive struct {
	Items   []string // operator allowlist of item identifiers
	BaseURL string   // test seam; empty means https://archive.org
	Fetcher *Fetcher

	health healthState
	mu     sync.Mutex
	cache  map[string]iaCacheEntry
}

type iaCacheEntry struct {
	at         time.Time
	restricted bool
	files      []iaFile
}

type iaFile struct {
	name string
	size int64
}

func (p *InternetArchive) Name() string { return "internet-archive" }

func (p *InternetArchive) Health() Health { return p.health.snapshot(false, "") }

func (p *InternetArchive) base() string {
	if p.BaseURL != "" {
		return strings.TrimSuffix(p.BaseURL, "/")
	}
	return "https://archive.org"
}

func (p *InternetArchive) fetcher() *Fetcher {
	if p.Fetcher != nil {
		clone := *p.Fetcher
		if clone.Timeout < 45*time.Second {
			clone.Timeout = titleUpdateTimeout
		}
		return &clone
	}
	return &Fetcher{
		AllowedHosts: []string{"archive.org", "*.archive.org"},
		Timeout:      titleUpdateTimeout,
	}
}

func (p *InternetArchive) allowlisted(item string) bool {
	if !ArchiveItemID.MatchString(item) {
		return false
	}
	for _, allowed := range p.Items {
		if allowed == item {
			return true
		}
	}
	return false
}

type iaMetadata struct {
	Metadata map[string]json.RawMessage `json:"metadata"`
	Files    []struct {
		Name    flexString `json:"name"`
		Size    flexString `json:"size"`
		Private flexString `json:"private"`
	} `json:"files"`
}

func iaRestricted(meta map[string]json.RawMessage) bool {
	raw, ok := meta["access-restricted-item"]
	if !ok {
		return false
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.EqualFold(strings.TrimSpace(s), "true")
	}
	var b bool
	return json.Unmarshal(raw, &b) == nil && b
}

// itemFiles returns the public TU-like files of one allowlisted item.
// Metadata is cached briefly so a check-all job does not refetch the
// same item once per title; downloads always revalidate fresh.
func (p *InternetArchive) itemFiles(ctx context.Context, item string, fresh bool) (iaCacheEntry, error) {
	if !fresh {
		p.mu.Lock()
		if entry, ok := p.cache[item]; ok && time.Since(entry.at) < 10*time.Minute {
			p.mu.Unlock()
			return entry, nil
		}
		p.mu.Unlock()
	}
	body, _, err := p.fetcher().Fetch(ctx, p.base()+"/metadata/"+url.PathEscape(item), jsonHeaders(), 4<<20)
	if err != nil {
		return iaCacheEntry{}, withProvider(err, p.Name(), "title-updates")
	}
	var meta iaMetadata
	if json.Unmarshal(body, &meta) != nil {
		return iaCacheEntry{}, providerError(p.Name(), "title-updates", KindMalformed, "archive metadata is not the expected JSON")
	}
	entry := iaCacheEntry{at: time.Now(), restricted: iaRestricted(meta.Metadata)}
	if !entry.restricted {
		for _, f := range meta.Files {
			name := strings.TrimSpace(string(f.Name))
			if name == "" || strings.EqualFold(strings.TrimSpace(string(f.Private)), "true") {
				continue // private files are never listed or fetched
			}
			if !tuFileName.MatchString(path.Base(name)) {
				continue
			}
			file := iaFile{name: name}
			if size, err := strconv.ParseInt(strings.TrimSpace(string(f.Size)), 10, 64); err == nil && size > 0 {
				file.size = size
			}
			entry.files = append(entry.files, file)
		}
	}
	p.mu.Lock()
	if p.cache == nil {
		p.cache = map[string]iaCacheEntry{}
	}
	p.cache[item] = entry
	p.mu.Unlock()
	return entry, nil
}

// iaCandidate builds a candidate for titleID from one item file, or
// reports false when the path does not encode that title.
func iaCandidate(item string, file iaFile, titleID string) (TUCandidate, bool) {
	// Only whole directory segments count as encoded IDs; the
	// tu<base>_... filename's hex is a base version, not a Media ID.
	mediaID := ""
	encoded := false
	segments := strings.Split(file.name, "/")
	for _, segment := range segments[:len(segments)-1] {
		if !hex8.MatchString(segment) {
			continue
		}
		switch token := strings.ToUpper(segment); {
		case token == titleID:
			encoded = true
		case token == "000B0000":
			// Content-type directory, not a Media ID.
		case mediaID == "":
			mediaID = token
		}
	}
	if !encoded {
		// A filename embedding the Title ID also attributes the file.
		for _, token := range hexToken.FindAllString(path.Base(file.name), -1) {
			if strings.EqualFold(token, titleID) {
				encoded = true
			}
		}
	}
	if !encoded {
		return TUCandidate{}, false
	}
	cand := TUCandidate{
		Ref: item + "/" + file.name, TitleID: titleID, MediaID: mediaID,
		Name: "", Size: file.size, Filename: path.Base(file.name),
		SourceHost: "archive.org",
	}
	// tu<8-hex base version>_... encodes the base version.
	base := path.Base(file.name)
	if len(base) > 10 && strings.EqualFold(base[:2], "tu") && hex8.MatchString(base[2:10]) {
		if n, err := strconv.ParseUint(base[2:10], 16, 32); err == nil {
			cand.BaseVersion = uint32(n)
		}
	}
	return cand, true
}

func (p *InternetArchive) ListTitleUpdates(ctx context.Context, titleID string) ([]TUCandidate, error) {
	if !validTitleID(titleID) {
		return nil, providerError(p.Name(), "title-updates", KindNotFound, "invalid title id")
	}
	titleID = strings.ToUpper(titleID)
	if len(p.Items) == 0 {
		return nil, providerError(p.Name(), "title-updates", KindDisabled, "no archive items allowlisted")
	}
	if p.health.inBackoff(time.Now()) {
		return nil, providerError(p.Name(), "title-updates", KindUnavailable, "backing off after failures")
	}
	out := []TUCandidate{}
	var firstErr error
	answered := false
	for _, item := range p.Items {
		if !ArchiveItemID.MatchString(item) {
			continue
		}
		entry, err := p.itemFiles(ctx, item, false)
		if err != nil {
			if ctx.Err() != nil {
				return nil, err
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		answered = true
		if entry.restricted {
			continue // gated item: fail closed, never attempt access
		}
		for _, file := range entry.files {
			if cand, ok := iaCandidate(item, file, titleID); ok {
				out = append(out, cand)
				if len(out) >= maxTUCandidates {
					p.health.recordSuccess("")
					return out, nil
				}
			}
		}
	}
	if firstErr != nil && (!answered || len(out) == 0) {
		// An allowlisted item failed and nothing was found: surface
		// the failure instead of recording a clean empty check.
		// Candidates from answering items are still returned.
		p.health.recordFailure(KindOf(firstErr).String(), time.Now())
		return nil, firstErr
	}
	p.health.recordSuccess("")
	return out, nil
}

func (p *InternetArchive) FetchTitleUpdate(ctx context.Context, cand TUCandidate, maxBytes int64, w io.Writer, progress func(done, total int64)) (FetchResult, error) {
	item, file, ok := strings.Cut(cand.Ref, "/")
	if !ok || !p.allowlisted(item) || file == "" || !tuFileName.MatchString(path.Base(file)) {
		return FetchResult{}, providerError(p.Name(), "title-update-download", KindNotFound, "invalid archive reference")
	}
	if p.health.inBackoff(time.Now()) {
		return FetchResult{}, providerError(p.Name(), "title-update-download", KindUnavailable, "backing off after failures")
	}
	// Revalidate fresh metadata so an item that became restricted, or a
	// file that became private, is never fetched.
	entry, err := p.itemFiles(ctx, item, true)
	if err != nil {
		if ctx.Err() == nil {
			p.health.recordFailure(KindOf(err).String(), time.Now())
		}
		return FetchResult{}, err
	}
	found := false
	if !entry.restricted {
		for _, f := range entry.files {
			if f.name == file {
				found = true
				break
			}
		}
	}
	if !found {
		return FetchResult{}, providerError(p.Name(), "title-update-download", KindNotFound, "archive file unavailable or restricted")
	}
	segments := strings.Split(file, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	headers := http.Header{}
	headers.Set("Accept", "application/octet-stream")
	// No credentials are ever attached; Fetcher also strips them
	// across the redirect to the *.archive.org download host.
	result, err := p.fetcher().FetchTo(ctx,
		p.base()+"/download/"+url.PathEscape(item)+"/"+strings.Join(segments, "/"),
		headers, maxBytes, w, progress)
	if err != nil {
		if ctx.Err() == nil {
			p.health.recordFailure(KindOf(err).String(), time.Now())
		}
		return FetchResult{}, withProvider(err, p.Name(), "title-update-download")
	}
	p.health.recordSuccess("")
	return result, nil
}
