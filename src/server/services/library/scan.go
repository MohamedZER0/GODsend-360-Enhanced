// Package library inventories a trusted, read-only library mount without network access.
package library

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Item describes a single package, never a merged game. Empty metadata and
// zero numeric fields mean unavailable. Directory hints never establish IDs.
type Item struct {
	ID                                              int64
	Path, Kind, ContentType, TitleID, MediaID, Name string
	Format, ContentID, Publisher, Validation        string
	TitleHint, TypeHint                             string
	Disc, Discs                                     uint8
	Version, BaseVersion                            uint32
	// TUNumber is the title-update number decoded from the TUPD
	// installer tag (kind=update only, 0 when unknown/unconfirmed).
	// It is distinct from Version, which carries the execution
	// (base) version for real update packages.
	TUNumber                                uint32
	Size, ModifiedNS                        int64
	Sensitive, LegacyCache, UpdateConfirmed bool
	Issues, Segments                        []string

	// Internal index data for incremental scans and structural checks.
	Identity, Fingerprint, HeaderStamp, HeaderDigest string
	HeaderSize, HeaderModifiedNS                     int64
	ExpectedSegments                                 uint32
	ExpectedBytes                                    uint64
	hasData                                          bool
}

var kinds = map[string]string{
	"00000001": "save", "00000002": "dlc", "00001000": "xbox360-title",
	"00003000": "xblig", "00004000": "installed-game", "00005000": "xbox-title",
	"00007000": "god", "00009000": "avatar", "00010000": "profile",
	"00020000": "picture", "00030000": "theme", "00060000": "save",
	"00080000": "demo", "00090000": "video", "000B0000": "update",
	"000C0000": "trailer", "000D0000": "xbla", "000E0000": "xblig",
	"00200000": "tv", "00300000": "music-video", "00400000": "game-video",
	"02000000": "xblig",
}
var id = regexp.MustCompile("^[0-9A-F]{8}$")
var segment = regexp.MustCompile("(?i)^Data[0-9]{4}$")
var legacyName = regexp.MustCompile("(?i)^tu[_0-9][a-z0-9_.-]*$")

func (i *Item) flag(issue string) {
	if !slices.Contains(i.Issues, issue) {
		i.Issues = append(i.Issues, issue)
	}
}

func inferred(p string) Item {
	dir := path.Dir(p)
	ct := strings.ToUpper(path.Base(dir))
	i := Item{Path: p, Kind: "unknown"}
	if id.MatchString(ct) {
		i.TypeHint = ct
		if t := strings.ToUpper(path.Base(path.Dir(dir))); id.MatchString(t) {
			i.TitleHint = t
		}
	}
	for _, part := range strings.Split(dir, "/") {
		if part == "00000001" || part == "00010000" || part == "00060000" {
			i.Sensitive = true
		}
		if len(part) == 16 && part != "0000000000000000" && id.MatchString(strings.ToUpper(part[:8])) && id.MatchString(strings.ToUpper(part[8:])) {
			i.Sensitive = true
		}
		if strings.EqualFold(part, "cache") && legacyName.MatchString(path.Base(p)) {
			i.LegacyCache = true
		}
	}
	return i
}

// Scan returns one record per file or GOD pair. Any I/O error invalidates the scan.
func Scan(root string) ([]Item, error) {
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return scanRoot(context.Background(), r, nil, nil)
}

func headerStamp(info fs.FileInfo) string {
	return fmt.Sprintf("%s/%d", stamp(info), changeNS(info))
}

func stamp(info fs.FileInfo) string {
	return fmt.Sprintf("%s/%d/%d", fileIdentity(info), info.Size(), info.ModTime().UnixNano())
}

// Header data can be reused independently of segment changes. Never reuse
// pair diagnostics or duplicate flags, which depend on this walk.
func (i Item) cachedHeader(fingerprint string) Item {
	i.Size, i.ModifiedNS = i.HeaderSize, i.HeaderModifiedNS
	i.Fingerprint = fingerprint
	i.Segments = nil
	i.hasData = false
	i.Issues = slices.DeleteFunc(slices.Clone(i.Issues), func(issue string) bool {
		switch issue {
		case "missing-data", "missing-segment", "unexpected-entry", "ambiguous-data", "segment-count", "segment-size", "duplicate-candidate", "pair-conflict":
			return true
		}
		return false
	})
	return i
}

func scanRoot(ctx context.Context, r *os.Root, cached map[string]Item, progress func(reused, visible bool)) ([]Item, error) {
	tree := r.FS()
	items := []Item{}
	pairs := map[string]int{}
	err := fs.WalkDir(tree, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !fs.ValidPath(p) {
			return fs.ErrInvalid
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			if !strings.HasSuffix(strings.ToLower(p), ".data") {
				return nil
			}
			base := p[:len(p)-5]
			if !fs.ValidPath(base) || base == "." {
				return nil
			}
			entries, err := fs.ReadDir(tree, p)
			if err != nil {
				return err
			}
			idx, ok := pairs[base]
			if inferred(base).TypeHint != "00007000" && (!ok || !items[idx].needsData()) && !slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return segment.MatchString(e.Name()) }) {
				return nil
			}
			if !ok {
				i := inferred(base)
				i.Kind = "god"
				i.flag("missing-header")
				info, err := d.Info()
				if err != nil {
					return err
				}
				i.Identity = fileIdentity(info)
				i.ModifiedNS = info.ModTime().UnixNano()
				i.Fingerprint = stamp(info)
				idx = len(items)
				items = append(items, i)
				pairs[base] = idx
				if progress != nil {
					progress(false, !i.Sensitive)
				}
			}
			i := &items[idx]
			if !i.needsData() {
				i.flag("pair-conflict")
			}
			if err := i.segments(ctx, p, entries); err != nil {
				return err
			}
			return fs.SkipDir
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		i := inferred(p)
		i.Identity = fileIdentity(info)
		// Keep ctime out of the move fingerprint. Renaming a header
		// changes ctime, but should still allow identity matching.
		i.Fingerprint = stamp(info)
		i.HeaderStamp = headerStamp(info)
		i.HeaderSize, i.HeaderModifiedNS = info.Size(), info.ModTime().UnixNano()
		i.Size, i.ModifiedNS = i.HeaderSize, i.HeaderModifiedNS

		old, ok := cached[p]
		reused := ok && i.Identity != "" && old.HeaderStamp == i.HeaderStamp
		if reused {
			i = old.cachedHeader(i.Fingerprint)
		} else if err := i.inspect(r); err != nil {
			return err
		}
		pairs[p] = len(items)
		items = append(items, i)
		if progress != nil {
			progress(reused, !i.Sensitive)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	seen := map[string]int{}
	for n := range items {
		i := &items[n]
		if i.needsData() && !i.hasData {
			i.flag("missing-data")
		}
		i.validate()
		if i.ContentType == "" || i.HeaderDigest == "" || i.Validation != "metadata-validated" {
			continue
		}
		key := fmt.Sprintf("%s/%d/%d", i.HeaderDigest, i.Size, len(i.Segments))
		if idx, ok := seen[key]; ok {
			for _, m := range []int{n, idx} {
				items[m].flag("duplicate-candidate")
				items[m].Validation = "duplicate-candidate"
			}
		} else {
			seen[key] = n
		}
	}
	return items, ctx.Err()
}

func (i Item) needsData() bool { return i.Kind == "god" || i.Format == "SVOD" }

func (i *Item) segments(ctx context.Context, dir string, entries []fs.DirEntry) error {
	if i.hasData {
		i.flag("ambiguous-data")
	}
	i.hasData = true
	slices.SortFunc(entries, func(a, b fs.DirEntry) int {
		return strings.Compare(strings.ToLower(a.Name()), strings.ToLower(b.Name()))
	})
	h := sha256.New()
	fmt.Fprintln(h, i.Fingerprint)
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !fs.ValidPath(e.Name()) {
			return fs.ErrInvalid
		}
		fmt.Fprintf(h, "%q\n", e.Name())
		if !segment.MatchString(e.Name()) || !e.Type().IsRegular() {
			i.flag("unexpected-entry")
			continue
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		fmt.Fprintln(h, stamp(info), changeNS(info))
		if !strings.EqualFold(e.Name(), fmt.Sprintf("Data%04d", len(i.Segments))) || info.Size() == 0 {
			i.flag("missing-segment")
		}
		i.Size += info.Size()
		i.ModifiedNS = max(i.ModifiedNS, info.ModTime().UnixNano())
		i.Segments = append(i.Segments, path.Join(dir, e.Name()))
	}
	i.Fingerprint = fmt.Sprintf("%x", h.Sum(nil))
	if len(i.Segments) == 0 {
		i.flag("missing-segment")
	}
	if i.ExpectedSegments != 0 && uint32(len(i.Segments)) != i.ExpectedSegments {
		i.flag("segment-count")
	}
	if i.ExpectedBytes != 0 && uint64(i.Size-i.HeaderSize) != i.ExpectedBytes {
		i.flag("segment-size")
	}
	return nil
}

func (i *Item) validate() {
	i.Validation = "discovered"
	if i.Format != "" {
		i.Validation = "structurally-valid"
	}
	if i.TitleID != "" || i.ContentType != "" {
		i.Validation = "metadata-validated"
	}
	for _, issue := range i.Issues {
		switch issue {
		case "malformed", "ambiguous-data", "unexpected-entry", "pair-conflict":
			i.Validation = "invalid"
			return
		case "missing-header", "missing-data", "missing-segment", "segment-count", "segment-size":
			i.Validation = "incomplete"
		case "unsupported":
			if i.Validation != "incomplete" {
				i.Validation = "unsupported"
			}
		}
	}
}
