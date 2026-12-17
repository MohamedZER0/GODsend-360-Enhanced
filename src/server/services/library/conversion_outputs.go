package library

// Outputs as conversion sources, output verification/removal and
// present/missing/modified state (v1.0.0, schema 8).

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

// outputAbs resolves an inventoried output name inside the output
// area, rejecting traversal, symlinks in any component, and anything
// outside the output root (in particular the library).
func (e *ConversionEngine) outputAbs(name string) (string, error) {
	if name == "" || !fs.ValidPath(name) || !filepath.IsAbs(e.opts.OutputDir) {
		return "", ErrConversionInvalid
	}
	abs := filepath.Join(e.opts.OutputDir, filepath.FromSlash(name))
	if !withinDir(abs, e.opts.OutputDir) || withinDir(abs, e.idx.root) {
		return "", ErrConversionInvalid
	}
	// Every existing component below the output root must be plain.
	rel, err := filepath.Rel(e.opts.OutputDir, abs)
	if err != nil {
		return "", ErrConversionInvalid
	}
	current := e.opts.OutputDir
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			return abs, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", ErrConversionInvalid
		}
	}
	return abs, nil
}

// outputTreeSize sums regular-file sizes of an output (file, GOD
// header+.data, or extracted folder). ok=false when absent/unsafe.
func (e *ConversionEngine) outputTreeSize(o ConversionOutput) (int64, bool) {
	abs, err := e.outputAbs(o.Name)
	if err != nil {
		return 0, false
	}
	var total int64
	add := func(root string) bool {
		info, err := os.Lstat(root)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return false
		}
		if info.Mode().IsRegular() {
			total += info.Size()
			return true
		}
		if !info.IsDir() {
			return false
		}
		ok := true
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.Type()&os.ModeSymlink != 0 {
				ok = false
				return nil
			}
			if d.Type().IsRegular() {
				if info, err := d.Info(); err == nil {
					total += info.Size()
				}
			}
			return nil
		})
		return ok
	}
	if !add(abs) {
		return 0, false
	}
	if o.Format == string(FormatGOD) {
		if !add(abs + ".data") {
			return 0, false
		}
	}
	return total, true
}

// annotateOutputState computes live state: missing when absent,
// modified when the on-disk size differs from the inventoried size
// (hash is only checked on explicit verify), otherwise present.
// Changed state is persisted best-effort.
func (e *ConversionEngine) annotateOutputState(ctx context.Context, o *ConversionOutput) {
	size, ok := e.outputTreeSize(*o)
	state := "present"
	switch {
	case !ok:
		state = "missing"
	case o.Size > 0 && size != o.Size:
		state = "modified"
	}
	if state != o.State {
		o.State = state
		_, _ = e.idx.db.ExecContext(ctx,
			"UPDATE conversion_outputs SET state=? WHERE id=?", state, o.ID)
	}
	if o.Routes == nil {
		o.Routes = routesForOutputFormat(o.Format)
	}
}

func (e *ConversionEngine) outputByID(ctx context.Context, id int64) (ConversionOutput, error) {
	outs, err := e.queryOutputs(ctx, "WHERE id=?", []any{id}, 1)
	if err != nil {
		return ConversionOutput{}, err
	}
	if len(outs) == 0 {
		return ConversionOutput{}, sql.ErrNoRows
	}
	return outs[0], nil
}

// OutputByID returns one inventoried output with live state.
func (e *ConversionEngine) OutputByID(ctx context.Context, id int64) (ConversionOutput, error) {
	return e.outputByID(ctx, id)
}

// outputHash recomputes the stored-hash equivalent for an output:
// file hash for single images/ZAR, GOD header hash, extracted-folder
// manifest hash (sorted "path\tsize\tsha256" lines).
func (e *ConversionEngine) outputHash(o ConversionOutput) (string, int64, error) {
	abs, err := e.outputAbs(o.Name)
	if err != nil {
		return "", 0, err
	}
	switch o.Format {
	case string(FormatGOD):
		sha, _, err := hashFileSHA256(abs)
		size, _ := e.outputTreeSize(o)
		return sha, size, err
	case string(FormatXEXExtracted):
		lines := []string{}
		var total int64
		err := filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.Type()&os.ModeSymlink != 0 {
				return ErrConversionInvalid
			}
			if !d.Type().IsRegular() {
				return nil
			}
			sha, size, err := hashFileSHA256(p)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(abs, p)
			if err != nil {
				return err
			}
			lines = append(lines, fmt.Sprintf("%s\t%d\t%s", filepath.ToSlash(rel), size, sha))
			total += size
			return nil
		})
		if err != nil {
			return "", 0, err
		}
		sort.Strings(lines)
		return convManifestHash(lines), total, nil
	default:
		return hashFileSHA256(abs)
	}
}

// VerifyOutput re-hashes and structurally verifies one output,
// updating verified/verified_ms/state. A mismatch is reported in the
// returned output state (modified/missing), not as an error, unless
// the output does not exist in the inventory.
func (e *ConversionEngine) VerifyOutput(ctx context.Context, id int64) (ConversionOutput, error) {
	o, err := e.outputByID(ctx, id)
	if err != nil {
		return o, err
	}
	now := tuNowMS()
	if o.State == "missing" {
		_, _ = e.idx.db.ExecContext(ctx,
			"UPDATE conversion_outputs SET verified=0,verified_ms=?,state='missing' WHERE id=?", now, id)
		o.Verified, o.VerifiedMS = false, now
		return o, nil
	}
	sha, _, hashErr := e.outputHash(o)
	structuralOK := true
	if o.Format != string(FormatZAR) {
		abs, err := e.outputAbs(o.Name)
		if err != nil {
			structuralOK = false
		} else if v, err := VerifyConversionOutput(abs, ConversionFormat(o.Format)); err != nil || !v.Valid ||
			(o.TitleID != "" && v.TitleID != o.TitleID) || (o.MediaID != "" && v.MediaID != o.MediaID) {
			structuralOK = false
		}
	}
	hashOK := hashErr == nil && (o.SHA256 == "" || strings.EqualFold(sha, o.SHA256))
	verified := hashOK && structuralOK && o.Format != string(FormatZAR)
	state := "present"
	if !hashOK || !structuralOK {
		state = "modified"
	}
	if _, err := e.idx.db.ExecContext(ctx,
		"UPDATE conversion_outputs SET verified=?,verified_ms=?,state=? WHERE id=?",
		verified, now, state, id); err != nil {
		return o, err
	}
	o.Verified, o.VerifiedMS, o.State = verified, now, state
	return o, nil
}

// RemoveOutput deletes a generated output (never an imported or
// downloaded original, never anything in the library) and its
// inventory row. confirm must be true.
func (e *ConversionEngine) RemoveOutput(ctx context.Context, id int64, confirm bool) error {
	if !confirm {
		return ErrConversionInvalid
	}
	o, err := e.outputByID(ctx, id)
	if err != nil {
		return err
	}
	if o.Format == string(FormatISOOriginal) {
		return ErrConversionInvalid
	}
	abs, err := e.outputAbs(o.Name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err == nil {
		if err := os.RemoveAll(abs); err != nil {
			return err
		}
		if o.Format == string(FormatGOD) {
			if err := os.RemoveAll(abs + ".data"); err != nil {
				return err
			}
		}
		syncDir(filepath.Dir(abs))
	}
	_, err = e.idx.db.ExecContext(ctx, "DELETE FROM conversion_outputs WHERE id=?", id)
	return err
}

// outputConversionSource builds a core source from a previous output
// after validating the intermediate (state, hash, structure,
// identity). The caller must not mutate the output during conversion.
func (e *ConversionEngine) outputConversionSource(ctx context.Context, o ConversionOutput) (ConversionSource, ConversionProbe, error) {
	if o.State != "present" {
		return ConversionSource{}, ConversionProbe{}, ErrConversionSourceUnavailable
	}
	kind := outputSourceKind(o.Format)
	if kind == "" {
		return ConversionSource{}, ConversionProbe{}, ErrConversionSourceUnavailable
	}
	// Validate the intermediate before conversion.
	sha, _, err := e.outputHash(o)
	if err != nil || (o.SHA256 != "" && !strings.EqualFold(sha, o.SHA256)) {
		return ConversionSource{}, ConversionProbe{}, convErr(ConvErrOutputInvalid, "source output hash mismatch")
	}
	abs, err := e.outputAbs(o.Name)
	if err != nil {
		return ConversionSource{}, ConversionProbe{}, ErrConversionSourceUnavailable
	}
	src := ConversionSource{
		Kind: kind, TitleID: o.TitleID, MediaID: o.MediaID,
		Disc: o.Disc, Discs: o.Discs, Name: o.GameName, Size: o.Size,
	}
	if src.Name == "" {
		src.Name = o.SourceName
	}
	switch kind {
	case "iso":
		src.Open = func() (*os.File, error) { return os.Open(abs) }
	case "god":
		src.Open = func() (*os.File, error) { return os.Open(abs) }
		entries, err := os.ReadDir(abs + ".data")
		if err != nil {
			return ConversionSource{}, ConversionProbe{}, ErrConversionSourceUnavailable
		}
		for _, entry := range entries {
			if entry.Type().IsRegular() {
				src.Segments = append(src.Segments, entry.Name())
			}
		}
		slices.Sort(src.Segments)
		src.OpenSegment = func(name string) (*os.File, error) {
			if name != path.Base(name) || strings.ContainsAny(name, "/\\\x00") {
				return nil, fs.ErrNotExist
			}
			return os.Open(filepath.Join(abs+".data", name))
		}
	case "xex":
		src.RootDir = abs
	}
	probe, err := ProbeConversionSource(src)
	if err != nil {
		return ConversionSource{}, ConversionProbe{}, err
	}
	if o.TitleID != "" && probe.TitleID != o.TitleID ||
		o.MediaID != "" && probe.MediaID != o.MediaID {
		return ConversionSource{}, ConversionProbe{}, convErr(ConvErrOutputInvalid, "source output identity mismatch")
	}
	return src, probe, nil
}

// routeHistory walks the provenance chain for notes (bounded).
func (e *ConversionEngine) routeHistory(ctx context.Context, parentID int64, route string) string {
	parts := []string{route}
	for parentID > 0 && len(parts) < 10 {
		var parentRoute string
		var grandparent int64
		err := e.idx.db.QueryRowContext(ctx,
			"SELECT route,parent_output_id FROM conversion_outputs WHERE id=?", parentID).
			Scan(&parentRoute, &grandparent)
		if err != nil {
			break
		}
		if parentRoute == "" {
			parentRoute = "output"
		}
		parts = append(parts, parentRoute)
		parentID = grandparent
	}
	return strings.Join(parts, " <- ")
}

// GodWithoutOriginal lists GOD catalog sources with no original ISO
// (neither an iso-original output nor a catalog ISO for the same
// title/media/disc).
func (e *ConversionEngine) GodWithoutOriginal(ctx context.Context) ([]ConversionSourceInfo, error) {
	sources, err := e.Sources(ctx, "", "")
	if err != nil {
		return nil, err
	}
	outputs, err := e.queryOutputs(ctx, "WHERE format=?", []any{string(FormatISOOriginal)}, 5000)
	if err != nil {
		return nil, err
	}
	haveOriginal := func(titleID, mediaID string, disc int) bool {
		for _, o := range outputs {
			if o.State != "present" || o.TitleID != titleID {
				continue
			}
			if mediaID == "" || o.MediaID == "" || o.MediaID == mediaID {
				if disc == 0 || o.Disc == 0 || o.Disc == disc {
					return true
				}
			}
		}
		for _, s := range sources {
			if s.Kind == "iso" && s.TitleID == titleID && titleID != "" &&
				(mediaID == "" || s.MediaID == "" || s.MediaID == mediaID) {
				return true
			}
		}
		return false
	}
	out := []ConversionSourceInfo{}
	for _, s := range sources {
		if s.Kind == "god" && !haveOriginal(s.TitleID, s.MediaID, s.Disc) {
			out = append(out, s)
		}
	}
	return out, nil
}
