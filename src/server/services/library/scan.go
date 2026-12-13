// Package library inventories a trusted, read-only library mount without network access.
package library

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"
)

type Item struct {
	Path, Kind, ContentType, TitleID, MediaID, Name string
	Disc, Discs                                     uint8
	Version                                         uint32
	Size                                            int64
	Sensitive                                       bool
	hasData                                         bool
	Issues                                          []string
}

var kinds = map[string]string{
	"00000001": "save", "00000002": "dlc", "00004000": "installed-game",
	"00005000": "xbox-title", "00007000": "god", "00009000": "avatar",
	"00010000": "profile", "00020000": "picture", "00030000": "theme",
	"00060000": "save", "00090000": "video", "00080000": "demo", "000B0000": "update", "000C0000": "trailer", "000D0000": "xbla",
	"000E0000": "xna", "00200000": "tv", "00400000": "game-video", "00300000": "music-video",
}
var id = regexp.MustCompile("^[0-9A-F]{8}$")
var segment = regexp.MustCompile("(?i)^Data[0-9]{4}$")

func (i *Item) flag(issue string) { i.Issues = append(i.Issues, issue) }

func inferred(p string) Item {
	dir := path.Dir(p)
	ct := strings.ToUpper(path.Base(dir))
	i := Item{Path: p, Kind: "unknown"}
	if id.MatchString(ct) {
		i.ContentType = ct
		if k := kinds[ct]; k != "" {
			i.Kind = k
		}
		if t := strings.ToUpper(path.Base(path.Dir(dir))); id.MatchString(t) {
			i.TitleID = t
		}
	}
	i.Sensitive = i.Kind == "save" || i.Kind == "profile"
	for _, part := range strings.Split(dir, "/") {
		if part == "00000001" || part == "00010000" || part == "00060000" {
			i.Sensitive = true
		}
		if len(part) == 16 && part != "0000000000000000" && id.MatchString(strings.ToUpper(part[:8])) && id.MatchString(strings.ToUpper(part[8:])) {
			i.Sensitive = true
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
	tree := r.FS()
	items := []Item{}
	pairs := map[string]int{}
	seen := map[[32]byte]int{}
	err = fs.WalkDir(tree, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			if strings.HasSuffix(strings.ToLower(p), ".data") {
				base := p[:len(p)-5]
				if !fs.ValidPath(base) || base == "." {
					return nil
				}
				entries, err := fs.ReadDir(tree, p)
				if err != nil {
					return err
				}
				idx, ok := pairs[base]
				if inferred(base).Kind != "god" && (!ok || items[idx].Kind != "god") && !slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return segment.MatchString(e.Name()) }) {
					return nil
				}
				if !ok {
					i := inferred(base)
					i.Kind = "god"
					i.flag("missing-header")
					items = append(items, i)
					pairs[base] = len(items) - 1
				}
				i := &items[pairs[base]]
				if i.Kind != "god" {
					i.flag("type-conflict")
				}
				if err := i.segments(entries); err != nil {
					return err
				}
				return fs.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		i := inferred(p)
		i.Size = info.Size()
		switch strings.ToLower(path.Ext(p)) {
		case ".iso":
			i.Kind = "iso"
		case ".xex":
			i.Kind = "xex"
		default:
			f, err := tree.Open(p)
			if err != nil {
				return err
			}
			defer f.Close()
			var header [0x171a]byte
			n, err := io.ReadFull(f, header[:])
			if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
				return err
			}
			if i.parse(header[:n]) {
				h := sha256.Sum256(header[:])
				if idx, ok := seen[h]; ok {
					i.flag("duplicate-candidate")
					if !slices.Contains(items[idx].Issues, "duplicate-candidate") {
						items[idx].flag("duplicate-candidate")
					}
				} else {
					seen[h] = len(items)
				}
			}
		}
		if i.Kind == "unknown" {
			i.flag("unsupported")
		}
		pairs[p] = len(items)
		items = append(items, i)
		return nil
	})
	if err != nil {
		return nil, err
	}
	for n := range items {
		i := &items[n]
		if i.Kind == "god" && !i.hasData {
			i.flag("missing-data")
		}
	}
	return items, nil
}

func (i *Item) segments(entries []fs.DirEntry) error {

	if i.hasData {
		i.flag("ambiguous-data")
	}
	i.hasData = true
	slices.SortFunc(entries, func(a, b fs.DirEntry) int {
		return strings.Compare(strings.ToLower(a.Name()), strings.ToLower(b.Name()))
	})
	count := 0
	for _, e := range entries {
		if !segment.MatchString(e.Name()) || !e.Type().IsRegular() {
			i.flag("unexpected-entry")
			continue
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		if !strings.EqualFold(e.Name(), fmt.Sprintf("Data%04d", count)) || info.Size() == 0 {
			if !slices.Contains(i.Issues, "missing-segment") {
				i.flag("missing-segment")
			}
		}
		count++
		i.Size += info.Size()
	}
	if count == 0 {
		i.flag("missing-segment")
	}
	return nil
}

// Only shared XContent metadata is read. No license, signature or payload validation.
func (i *Item) parse(b []byte) bool {
	switch string(b[:min(4, len(b))]) {
	case "LIVE", "PIRS", "CON ":
	default:
		if i.Kind != "unknown" {
			i.flag("malformed")
		}
		return false
	}
	if len(b) >= 0x348 {
		ct := binary.BigEndian.Uint32(b[0x344:])
		i.Sensitive = i.Sensitive || ct == 1 || ct == 0x10000 || ct == 0x60000
	}
	if len(b) >= 0x379 && binary.BigEndian.Uint64(b[0x371:]) != 0 {
		i.Sensitive = true
	}
	if len(b) < 0x171a {
		i.flag("malformed")
		return false
	}
	declared := binary.BigEndian.Uint32(b[0x340:])
	if declared < 0x171a || int64(declared) > i.Size {
		i.flag("malformed")
	}
	hexID := func(off int) string { return fmt.Sprintf("%X", b[off:off+4]) }
	ct, title := hexID(0x344), hexID(0x360)
	if i.ContentType != "" && ct != i.ContentType {
		i.flag("type-conflict")
	}
	i.ContentType = ct
	i.Kind = kinds[ct]
	if i.Kind == "" {
		i.Kind = "unknown"
	}
	if title != "00000000" {
		if i.TitleID != "" && title != i.TitleID {
			i.flag("title-conflict")
		}
		i.TitleID = title
	}
	if media := hexID(0x354); media != "00000000" {
		i.MediaID = media
	}
	i.Version = binary.BigEndian.Uint32(b[0x358:])
	i.Disc, i.Discs = b[0x366], b[0x367]

	for off := 0x411; off < 0xd11 && i.Name == ""; off += 256 {
		var units []uint16
		for j := off; j < off+256; j += 2 {
			c := binary.BigEndian.Uint16(b[j:])
			if c == 0 {
				break
			}
			units = append(units, c)
		}
		i.Name = strings.TrimSpace(string(utf16.Decode(units)))
	}
	return true
}
