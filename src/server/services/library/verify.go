package library

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
)

// Verify streams one scanned package on a stable read-only mount. expected
// maps slash-relative file paths to SHA-256 hex from a trusted local manifest.
// Verification concerns file bytes only, not Xbox signatures or licenses.
// Only the returned copy is promoted. No database or filesystem writes occur.
func Verify(ctx context.Context, root string, item Item, expected map[string]string) (Item, error) {
	if err := ctx.Err(); err != nil {
		return Item{}, err
	}
	switch item.Validation {
	case "invalid", "incomplete", "unsupported":
		return Item{}, errors.New("package is not eligible for verification")
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return Item{}, err
	}
	defer r.Close()

	if item.HeaderStamp != "" {
		header, err := checkedStat(r, item.Path)
		if err != nil {
			return Item{}, err
		}
		if headerStamp(header) != item.HeaderStamp {
			return Item{}, errors.New("header changed since scan")
		}
	}
	if item.needsData() {
		if len(item.Segments) == 0 || len(item.Segments) > 10000 {
			return Item{}, errors.New("invalid GOD segment count")
		}
		dir := path.Dir(item.Segments[0])
		if !strings.HasPrefix(dir, item.Path) || !strings.EqualFold(dir[len(item.Path):], ".data") {
			return Item{}, errors.New("unexpected GOD data directory")
		}
		for n, p := range item.Segments {
			if path.Dir(p) != dir || !strings.EqualFold(path.Base(p), fmt.Sprintf("Data%04d", n)) {
				return Item{}, errors.New("unexpected GOD segment")
			}
		}
		// An additional file since scanning invalidates the selected package.
		info, err := checkedStat(r, dir)
		if err != nil {
			return Item{}, err
		}
		if !info.IsDir() {
			return Item{}, errors.New("missing GOD directory")
		}
		d, err := r.Open(dir)
		if err != nil {
			return Item{}, err
		}
		entries, err := d.ReadDir(len(item.Segments) + 1)
		d.Close()
		if err != nil || len(entries) != len(item.Segments) {
			return Item{}, errors.New("GOD directory changed since scan")
		}
	} else if len(item.Segments) > 0 {
		return Item{}, errors.New("unexpected package segments")
	}

	// Reject an incomplete manifest before reading any large file.
	paths := append([]string{item.Path}, item.Segments...)
	hashes := make([][sha256.Size]byte, len(paths))
	for n, p := range paths {
		if len(expected[p]) != 2*sha256.Size {
			return Item{}, errors.New("missing or invalid SHA-256")
		}
		if _, err := hex.Decode(hashes[n][:], []byte(expected[p])); err != nil {
			return Item{}, errors.New("invalid SHA-256")
		}
	}
	buf := make([]byte, 128*1024)
	var size int64
	for i, p := range paths {
		n, err := verifyFile(ctx, r, p, hashes[i][:], buf)
		if err != nil {
			return Item{}, err
		}
		size += n
	}
	if size != item.Size {
		return Item{}, errors.New("package size changed since scan")
	}
	item.Validation = "integrity-verified"
	return item, nil
}

// os.Root enforces containment. Also refuse links pointing within the root.
func checkedStat(r *os.Root, p string) (fs.FileInfo, error) {
	if !fs.ValidPath(p) || p == "." || strings.ContainsAny(p, "\\:") {
		return nil, fs.ErrInvalid
	}
	var prefix string
	for _, part := range strings.Split(p, "/") {
		prefix = path.Join(prefix, part)
		info, err := r.Lstat(prefix)
		if err != nil {
			return nil, err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return nil, errors.New("links cannot be verified")
		}
		if prefix == p {
			return info, nil
		}
	}
	return nil, fs.ErrInvalid
}

func verifyFile(ctx context.Context, r *os.Root, p string, want, buf []byte) (int64, error) {
	before, err := checkedStat(r, p)
	if err != nil {
		return 0, err
	}
	if !before.Mode().IsRegular() || before.Size() == 0 {
		return 0, errors.New("expected a nonempty regular file")
	}
	f, err := r.Open(p)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	h := sha256.New()
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		n, err := f.Read(buf)
		h.Write(buf[:n])
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, err
		}
	}
	after, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) || changeNS(before) != changeNS(after) {
		return 0, errors.New("file changed during verification")
	}
	if !bytes.Equal(h.Sum(nil), want) {
		return 0, errors.New("SHA-256 mismatch")
	}
	return after.Size(), nil
}
