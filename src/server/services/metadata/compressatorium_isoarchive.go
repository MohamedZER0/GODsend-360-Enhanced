package metadata

// Original-ISO Internet Archive acquisition (v1.0.0). This uses a
// SEPARATE operator allowlist from title updates: allowlisting an
// item for title updates does not authorize ISO downloads and vice
// versa. Only allowlisted item identifiers are contacted, with no
// credentials ever sent; restricted items and private files are
// skipped (fail closed, no authentication bypass). Owning a game is
// not authorization to download it; the operator is responsible for
// only allowlisting items they are authorized to obtain.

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
	"time"
)

// ISOCandidate is one discovered original-ISO file in an allowlisted
// archive item. Ref is opaque ("<item>/<file>"), never a URL.
type ISOCandidate struct {
	Ref         string
	TitleID     string
	MediaID     string
	Edition     string
	Region      string
	Disc        int
	Discs       int
	Name        string
	Size        int64
	SHA256      string // from item metadata when present
	TrustedHash bool   // SHA256 came from the item metadata itself
}

// ISOArchive lists and streams original ISOs from allowlisted items.
type ISOArchive struct {
	Items   []string // operator allowlist, distinct from title updates
	BaseURL string   // test seam; empty means https://archive.org
	Fetcher *Fetcher
}

func (p *ISOArchive) Name() string { return "internet-archive-iso" }

func (p *ISOArchive) base() string {
	if p.BaseURL != "" {
		return strings.TrimSuffix(p.BaseURL, "/")
	}
	return "https://archive.org"
}

func (p *ISOArchive) fetcher() *Fetcher {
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

func (p *ISOArchive) allowlisted(item string) bool {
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

type isoIAFile struct {
	name   string
	size   int64
	sha256 string
}

// itemISOFiles returns public .iso files of one allowlisted item.
// restricted=true means the whole item is gated and must be skipped.
func (p *ISOArchive) itemISOFiles(ctx context.Context, item string) (files []isoIAFile, restricted bool, err error) {
	body, _, err := p.fetcher().Fetch(ctx, p.base()+"/metadata/"+url.PathEscape(item), jsonHeaders(), 4<<20)
	if err != nil {
		return nil, false, withProvider(err, p.Name(), "iso-candidates")
	}
	var meta struct {
		Metadata map[string]json.RawMessage `json:"metadata"`
		Files    []struct {
			Name    flexString `json:"name"`
			Size    flexString `json:"size"`
			Private flexString `json:"private"`
			SHA256  flexString `json:"sha256"`
		} `json:"files"`
	}
	if json.Unmarshal(body, &meta) != nil {
		return nil, false, providerError(p.Name(), "iso-candidates", KindMalformed, "archive metadata is not the expected JSON")
	}
	if iaRestricted(meta.Metadata) {
		return nil, true, nil
	}
	for _, f := range meta.Files {
		name := strings.TrimSpace(string(f.Name))
		if name == "" || strings.EqualFold(strings.TrimSpace(string(f.Private)), "true") {
			continue
		}
		if !strings.EqualFold(path.Ext(name), ".iso") {
			continue
		}
		file := isoIAFile{name: name}
		if size, err := strconv.ParseInt(strings.TrimSpace(string(f.Size)), 10, 64); err == nil && size > 0 {
			file.size = size
		}
		sha := strings.ToLower(strings.TrimSpace(string(f.SHA256)))
		if len(sha) == 64 && hexToken.MatchString(sha[:8]) {
			valid := true
			for _, r := range sha {
				if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
					valid = false
				}
			}
			if valid {
				file.sha256 = sha
			}
		}
		files = append(files, file)
	}
	return files, false, nil
}

var (
	isoDiscPattern   = regexp.MustCompile(`(?i)\b(?:disc|disk|cd)\s*([1-9])\b`)
	isoDiscsPattern  = regexp.MustCompile(`(?i)\b(?:disc|disk|cd)\s*[1-9]\s*(?:of|/)\s*([1-9])\b`)
	isoRegionPattern = regexp.MustCompile(`(?i)\b(USA|Europe|Japan|PAL|NTSC(?:-U|-J)?|Region Free)\b`)
)

// isoCandidateIdentity extracts advisory identity from a file path:
// whole 8-hex directory segments or filename tokens are Title/Media
// candidates (first is title, second media); disc/region come from
// common naming tags. Content identity is verified after download.
func isoCandidateIdentity(item string, file isoIAFile) ISOCandidate {
	cand := ISOCandidate{
		Ref: item + "/" + file.name, Name: path.Base(file.name),
		Size: file.size, SHA256: file.sha256, TrustedHash: file.sha256 != "",
	}
	var tokens []string
	for _, segment := range strings.Split(file.name, "/") {
		if hex8.MatchString(segment) && segment != "00007000" && segment != "000B0000" {
			tokens = append(tokens, strings.ToUpper(segment))
		}
	}
	if len(tokens) == 0 {
		for _, token := range hexToken.FindAllString(path.Base(file.name), -1) {
			// Skip pure-digit tokens (years/sizes) as identity.
			if strings.Trim(token, "0123456789") != "" {
				tokens = append(tokens, strings.ToUpper(token))
			}
		}
	}
	if len(tokens) > 0 {
		cand.TitleID = tokens[0]
	}
	if len(tokens) > 1 {
		cand.MediaID = tokens[1]
	}
	if m := isoDiscPattern.FindStringSubmatch(file.name); m != nil {
		cand.Disc, _ = strconv.Atoi(m[1])
	}
	if m := isoDiscsPattern.FindStringSubmatch(file.name); m != nil {
		cand.Discs, _ = strconv.Atoi(m[1])
	}
	if m := isoRegionPattern.FindStringSubmatch(file.name); m != nil {
		cand.Region = m[1]
	}
	return cand
}

// ListISOCandidates discovers candidates from every allowlisted
// item. Restricted items are skipped; an item error only fails the
// listing when no item answered.
func (p *ISOArchive) ListISOCandidates(ctx context.Context) ([]ISOCandidate, error) {
	if len(p.Items) == 0 {
		return nil, providerError(p.Name(), "iso-candidates", KindDisabled, "no archive items allowlisted for original ISOs")
	}
	out := []ISOCandidate{}
	var firstErr error
	answered := false
	for _, item := range p.Items {
		if !ArchiveItemID.MatchString(item) {
			continue
		}
		files, restricted, err := p.itemISOFiles(ctx, item)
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
		if restricted {
			continue
		}
		for _, file := range files {
			out = append(out, isoCandidateIdentity(item, file))
			if len(out) >= 1000 {
				return out, nil
			}
		}
	}
	if firstErr != nil && !answered {
		return nil, firstErr
	}
	return out, nil
}

// FetchISO streams one candidate after revalidating fresh metadata
// (an item that became restricted, or a file that became private,
// is never fetched). No credentials are attached.
func (p *ISOArchive) FetchISO(ctx context.Context, ref string, maxBytes int64, w io.Writer, progress func(done, total int64)) (FetchResult, error) {
	item, file, ok := strings.Cut(ref, "/")
	if !ok || !p.allowlisted(item) || file == "" || !strings.EqualFold(path.Ext(file), ".iso") {
		return FetchResult{}, providerError(p.Name(), "iso-download", KindNotFound, "invalid archive reference")
	}
	files, restricted, err := p.itemISOFiles(ctx, item)
	if err != nil {
		return FetchResult{}, err
	}
	found := false
	if !restricted {
		for _, f := range files {
			if f.name == file {
				found = true
				break
			}
		}
	}
	if !found {
		return FetchResult{}, providerError(p.Name(), "iso-download", KindNotFound, "archive file unavailable or restricted")
	}
	segments := strings.Split(file, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	headers := http.Header{}
	headers.Set("Accept", "application/octet-stream")
	result, err := p.fetcher().FetchTo(ctx,
		p.base()+"/download/"+url.PathEscape(item)+"/"+strings.Join(segments, "/"),
		headers, maxBytes, w, progress)
	if err != nil {
		return FetchResult{}, withProvider(err, p.Name(), "iso-download")
	}
	return result, nil
}
