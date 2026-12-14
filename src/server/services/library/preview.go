package library

import (
	"context"
	"os"
	"path"
	"slices"
	"strings"
)

// CheckSource rejects stale catalog entries without streaming game payloads.
// This metadata check does not guarantee byte integrity or authorize copying.
func (x *Index) CheckSource(ctx context.Context, item Item) error {
	var mount string
	if err := x.db.QueryRowContext(ctx, "SELECT mount FROM catalog").Scan(&mount); err != nil {
		return err
	}
	r, err := os.OpenRoot(x.root)
	if err != nil {
		return ErrUnavailable
	}
	defer r.Close()
	root, err := r.Stat(".")
	if err != nil || mount == "" || fileIdentity(root) != mount {
		return ErrMountChanged
	}
	st, err := checkedStat(r, item.Path)
	if err != nil || !st.Mode().IsRegular() || headerStamp(st) != item.HeaderStamp {
		return ErrSourceChanged
	}
	fresh := inferred(item.Path)
	fresh.HeaderStamp = item.HeaderStamp
	fresh.Fingerprint = stamp(st)
	fresh.HeaderSize = st.Size()
	fresh.Size = st.Size()
	if err = fresh.inspect(r); err != nil || fresh.HeaderDigest != item.HeaderDigest {
		return ErrSourceChanged
	}
	if item.needsData() {
		if len(item.Segments) == 0 || len(item.Segments) > 10000 {
			return ErrSourceChanged
		}
		dir := path.Dir(item.Segments[0])
		if !strings.EqualFold(dir, item.Path+".data") {
			return ErrSourceChanged
		}
		info, e := checkedStat(r, dir)
		if e != nil || !info.IsDir() {
			return ErrSourceChanged
		}
		d, e := r.Open(dir)
		if e != nil {
			return ErrSourceChanged
		}
		entries, e := d.ReadDir(len(item.Segments) + 1)
		d.Close()
		if e != nil || len(entries) != len(item.Segments) {
			return ErrSourceChanged
		}
		if err = fresh.segments(ctx, dir, entries); err != nil {
			return err
		}
	}
	if fresh.Fingerprint != item.Fingerprint || fresh.Size != item.Size || !slices.Equal(fresh.Segments, item.Segments) {
		return ErrSourceChanged
	}
	return ctx.Err()
}

// UpdateEvidence applies the same advisory rules used by the catalog to a selected pair.
func UpdateEvidence(base, update Item) (string, string) { return compatibility(base, update) }
