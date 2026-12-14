package library

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"unicode/utf16"
)

var be = binary.BigEndian
var le = binary.LittleEndian

func (i *Item) inspect(root *os.Root) error {
	f, err := root.Open(i.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := i.checkHeader(root, f); err != nil {
		return err
	}
	// Include the installer tag and its two version fields following the fixed XContent metadata.
	b := make([]byte, min(i.Size, 0x9726))
	if _, err := io.ReadFull(f, b); err != nil {
		return err
	}
	i.HeaderDigest = fmt.Sprintf("%x", sha256.Sum256(b))
	magic := string(b[:min(4, len(b))])
	ext := strings.ToLower(path.Ext(i.Path))
	switch {
	case magic == "LIVE" || magic == "PIRS" || magic == "CON ":
		i.packageMetadata(b)
	case magic == "XEX2" || magic == "XBEH" || ext == ".xex" || ext == ".xbe":
		i.executable(b, ext)
	case ext == ".iso":
		if err := i.discImage(f); err != nil {
			return err
		}
	case i.LegacyCache:
		i.Kind = "update"
		i.flag("unsupported")
	case i.TypeHint == "00007000":
		i.Kind = "god"
		i.flag("malformed")
	default:
		i.flag("unsupported")
	}
	return i.checkHeader(root, f)
}

// Reject a header that changed in place or was swapped out during a read.
// A successful fstat alone would miss a rename over the directory entry.
func (i Item) checkHeader(root *os.Root, f *os.File) error {
	st, err := f.Stat()
	if err != nil {
		return err
	}
	entry, err := root.Lstat(i.Path)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || !os.SameFile(st, entry) || headerStamp(st) != i.HeaderStamp || headerStamp(entry) != i.HeaderStamp {
		return ErrSourceChanged
	}
	return nil
}

func readText(b []byte, order binary.ByteOrder) string {
	var units []uint16
	for len(b) >= 2 {
		c := order.Uint16(b)
		if c == 0 {
			break
		}
		units = append(units, c)
		b = b[2:]
	}
	return strings.TrimSpace(string(utf16.Decode(units)))
}

func (i *Item) execution(b []byte) {
	if media := be.Uint32(b); media != 0 {
		i.MediaID = fmt.Sprintf("%08X", media)
	}
	i.Version = be.Uint32(b[4:])
	i.BaseVersion = be.Uint32(b[8:])
	if title := be.Uint32(b[12:]); title != 0 {
		i.TitleID = fmt.Sprintf("%08X", title)
		if i.TitleHint != "" && i.TitleHint != i.TitleID {
			i.flag("title-conflict")
		}
	}
	i.Disc, i.Discs = b[18], b[19]
	if i.Discs != 0 && i.Disc > i.Discs {
		i.flag("malformed")
	}
}

func (i *Item) packageMetadata(b []byte) {
	if len(b) >= 0x348 {
		i.ContentType = fmt.Sprintf("%08X", be.Uint32(b[0x344:]))
		if i.TypeHint != "" && i.TypeHint != i.ContentType {
			i.flag("type-conflict")
		}
		if k := kinds[i.ContentType]; k != "" {
			i.Kind = k
		}
		i.Sensitive = i.Sensitive || i.Kind == "save" || i.Kind == "profile"
	}
	if len(b) >= 0x379 && be.Uint64(b[0x371:]) != 0 {
		i.Sensitive = true
	}
	if len(b) < 0x971a {
		i.flag("malformed")
		return
	}
	declared := be.Uint32(b[0x340:])
	if b[0x379] != 0x24 || declared < 0x971a || int64(declared) > i.Size {
		i.flag("malformed")
		return
	}
	if !bytes.Equal(b[0x32c:0x340], make([]byte, 20)) {
		i.ContentID = fmt.Sprintf("%X", b[0x32c:0x340])
	}
	i.execution(b[0x354:])
	switch be.Uint32(b[0x3a9:]) {
	case 0:
		i.Format = "STFS"
	case 1:
		i.Format = "SVOD"
		i.ExpectedSegments = be.Uint32(b[0x39d:])
		i.ExpectedBytes = be.Uint64(b[0x3a1:])
	default:
		i.flag("unsupported")
	}
	for off := 0x411; off < 0xd11 && i.Name == ""; off += 256 {
		i.Name = readText(b[off:off+256], be)
	}
	i.Publisher = readText(b[0x1611:0x1691], be)
	if i.Kind == "unknown" {
		i.flag("unsupported")
	}
	if i.Kind == "update" && declared >= 0x971e && len(b) >= 0x971e {
		if string(b[0x971a:0x971e]) == "TUPD" {
			if declared < 0x9726 || len(b) < 0x9726 {
				i.flag("malformed")
				return
			}
			// Installer versions describe the update. Do not substitute the common
			// execution fields when these versions are unavailable.
			i.BaseVersion = be.Uint32(b[0x971e:])
			i.Version = be.Uint32(b[0x9722:])
			i.UpdateConfirmed = true
		}
	}

}

func (i *Item) executable(b []byte, ext string) {
	magic := string(b[:min(len(b), 4)])
	if magic == "XBEH" || (magic != "XEX2" && ext == ".xbe") {
		i.Kind = "xbox-title"
		if len(b) < 0x11c || magic != "XBEH" {
			i.flag("malformed")
			return
		}
		off := int64(le.Uint32(b[0x118:])) - int64(le.Uint32(b[0x104:]))
		if off < 0x11c || off+92 > int64(len(b)) {
			i.flag("malformed")
			return
		}
		i.Format = "XBE"
		if t := le.Uint32(b[off+8:]); t != 0 {
			i.TitleID = fmt.Sprintf("%08X", t)
		}
		i.Name = readText(b[off+12:off+92], le)
		return
	}
	i.Kind = "xex"
	if len(b) < 24 || magic != "XEX2" {
		i.flag("malformed")
		return
	}
	i.Format = "XEX"
	count := be.Uint32(b[20:])
	if count > uint32((len(b)-24)/8) {
		i.flag("malformed")
		return
	}
	for pos := 24; pos < 24+int(count)*8; pos += 8 {
		if be.Uint32(b[pos:]) == 0x40006 {
			off := be.Uint32(b[pos+4:])
			if off < 24+count*8 || off > uint32(len(b)-24) {
				i.flag("malformed")
				return
			}
			i.execution(b[off:])
			return
		}
	}
}

// Probe XDVDFS partition descriptors with constant memory. Avoid the legacy
// converter's path-based reader and allocations from untrusted table lengths.
func (i *Item) discImage(f *os.File) error {
	i.Kind = "iso"
	for _, base := range []int64{0, 0xfd90000, 0x18300000, 0x2080000} {
		off := base + 32*2048
		var desc [28]byte
		if off+28 > i.Size {
			continue
		}
		if _, err := f.ReadAt(desc[:], off); err != nil {
			return err
		}
		if string(desc[:20]) != "MICROSOFT*XBOX*MEDIA" {
			continue
		}
		start := base + int64(le.Uint32(desc[20:]))*2048
		size := int64(le.Uint32(desc[24:]))
		if size < 14 || start+size > i.Size || start <= off {
			i.flag("malformed")
			return nil
		}
		i.Format = "ISO"
		return nil
	}
	i.flag("unsupported")
	return nil
}
