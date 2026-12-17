package library

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func openFixture(t *testing.T, data, root string) *Index {
	t.Helper()
	x, err := Open(data, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { x.Close() })
	return x
}
func mustScan(t *testing.T, x *Index, o Options) Report {
	t.Helper()
	r, err := x.Scan(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
func TestIndexLifecycle(t *testing.T) {
	root, data := t.TempDir(), t.TempDir()
	putFixture(t, root, "game", syntheticHeader(2, 1))
	putFixture(t, root, "old.iso", []byte("disc"))
	x := openFixture(t, data, root)
	r := mustScan(t, x, Options{})
	if r.Added != 2 || r.Generation != 1 {
		t.Fatal(r)
	}
	if err := x.Close(); err != nil {
		t.Fatal(err)
	}
	x = openFixture(t, data, root)
	saved, err := x.LastScan(t.Context())
	if err != nil || saved.Generation != 1 {
		t.Fatal(saved, err)
	}
	r = mustScan(t, x, Options{})
	if r.Reused != 2 || r.Added+r.Modified != 0 {
		t.Fatal(r)
	}
	if err := os.Rename(filepath.Join(root, "old.iso"), filepath.Join(root, "new.iso")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "game")); err != nil {
		t.Fatal(err)
	}
	putFixture(t, root, "game", []byte("modified"))
	putFixture(t, root, "another", []byte("more"))
	r = mustScan(t, x, Options{})
	if r.Added != 1 || r.Modified != 1 || r.Moved != 1 || r.Missing != 0 {
		t.Fatal(r)
	}
	if err := os.Remove(filepath.Join(root, "game")); err != nil {
		t.Fatal(err)
	}
	r = mustScan(t, x, Options{Full: true})
	if r.Missing != 1 || r.Reused != 0 {
		t.Fatal(r)
	}
	page, err := x.Query(t.Context(), Filter{Missing: true})
	if err != nil || page.Total != 1 || page.Items[0].Path != "game" {
		t.Fatal(page, err)
	}
	putFixture(t, root, "game", syntheticHeader(2, 1))
	if r = mustScan(t, x, Options{}); r.Restored != 1 || r.Added != 0 {
		t.Fatal(r)
	}
}
func TestMountGuards(t *testing.T) {
	root := filepath.Join(t.TempDir(), "library")
	putFixture(t, root, "a", []byte("x"))
	data := t.TempDir()
	x := openFixture(t, data, root)
	mustScan(t, x, Options{})
	if err := os.Rename(root, root+".away"); err != nil {
		t.Fatal(err)
	}
	x.Close()
	x = openFixture(t, data, root)
	if _, err := x.Scan(t.Context(), Options{}); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	if err := os.Mkdir(root, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := x.Scan(t.Context(), Options{AllowEmpty: true}); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	if _, err := x.Scan(t.Context(), Options{AcceptMount: true}); !errors.Is(err, ErrEmpty) {
		t.Fatal(err)
	}
	if p, err := x.Query(t.Context(), Filter{}); err != nil || p.Total != 1 {
		t.Fatal(p, err)
	}
	if r := mustScan(t, x, Options{AcceptMount: true, AllowEmpty: true}); r.Missing != 1 {
		t.Fatal(r)
	}
}
func TestMigration(t *testing.T) {
	root, data := t.TempDir(), t.TempDir()
	putFixture(t, root, "a", []byte{1})
	x := openFixture(t, data, root)
	mustScan(t, x, Options{})
	if _, err := x.db.Exec("DROP TABLE iso_candidates; DROP TABLE conversion_job_items; DROP TABLE conversion_jobs; DROP TABLE conversion_outputs; DROP TABLE title_update_job_items; DROP TABLE title_update_jobs; DROP TABLE title_updates; DROP TABLE title_update_checks; DROP TABLE metadata_job_items; DROP TABLE metadata_jobs; DROP TABLE artwork; DROP TABLE app_settings; DROP TABLE provider_config; DROP TABLE package_metadata; DROP TABLE title_metadata; DROP TABLE scan_jobs; DROP TABLE scans; DROP INDEX by_validation; PRAGMA user_version=1"); err != nil {
		t.Fatal(err)
	}
	x.Close()
	x = openFixture(t, data, root)
	if r := mustScan(t, x, Options{}); r.Generation != 2 || r.Reused != 1 {
		t.Fatal(r)
	}
	if _, err := x.db.Exec("PRAGMA user_version=999"); err != nil {
		t.Fatal(err)
	}
	x.Close()
	if _, err := Open(data, root); err == nil {
		t.Fatal("future schema accepted")
	}
}
func TestAtomicScan(t *testing.T) {
	root := t.TempDir()
	putFixture(t, root, "a", []byte{1})
	x := openFixture(t, t.TempDir(), root)
	mustScan(t, x, Options{})
	putFixture(t, root, "b", []byte{1})
	putFixture(t, root, "c", []byte{1})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := x.Scan(ctx, Options{Progress: func(r Report) {
			if r.Seen == 1 {
				close(ready)
				<-ctx.Done()
			}
		}})
		done <- err
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("unexpected early return %v", err)
	}
	if p, err := x.Query(t.Context(), Filter{}); err != nil || p.Total != 1 {
		t.Fatal(p, err)
	}
	if _, err := x.Scan(t.Context(), Options{}); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := x.db.Exec("CREATE TRIGGER fail_scan BEFORE INSERT ON scans BEGIN SELECT RAISE(ABORT,'interruption'); END"); err != nil {
		t.Fatal(err)
	}
	if _, err := x.Scan(t.Context(), Options{}); err == nil {
		t.Fatal("expected rollback")
	}
	if p, err := x.Query(t.Context(), Filter{}); err != nil || p.Total != 1 {
		t.Fatal(p, err)
	}
	if saved, err := x.LastScan(t.Context()); err != nil || saved.Generation != 1 {
		t.Fatal(saved, err)
	}
}
func TestDataSeparation(t *testing.T) {
	root, data := t.TempDir(), t.TempDir()
	if err := os.Symlink(root, filepath.Join(data, "alias")); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{root, filepath.Join(root, "data"), filepath.Join(data, "alias", "nested")} {
		if _, err := Open(d, root); err == nil {
			t.Fatal("unsafe storage", d)
		}
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
}
func TestLargeReadOnlyIndex(t *testing.T) {
	if testing.Short() {
		t.Skip("large fixture")
	}
	root := t.TempDir()
	for n := 0; n < 2048; n++ {
		putFixture(t, root, fmt.Sprintf("item-%05d", n), syntheticHeader(2, byte(n%8+1)))
	}
	if err := os.Chmod(root, 0555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(root, 0755)
	x := openFixture(t, t.TempDir(), root)
	for j, o := range []Options{{}, {}, {Full: true}} {
		r := mustScan(t, x, o)
		t.Logf("pass %d: %+v", j, r)
		if r.Seen != 2048 || j == 1 && r.Reused != 2048 || j == 2 && r.Reused != 0 {
			t.Fatal(r)
		}
	}
	if p, err := x.Query(t.Context(), Filter{Offset: 2047}); err != nil || len(p.Items) != 1 || p.Total != 2048 {
		t.Fatal(p, err)
	}
}

func TestFullRefreshAndSegmentChange(t *testing.T) {
	root := t.TempDir()
	putFixture(t, root, "a", syntheticHeader(0x7000, 1))
	putFixture(t, root, "a.data/Data0000", []byte{1})
	x := openFixture(t, t.TempDir(), root)
	mustScan(t, x, Options{})
	putFixture(t, root, "a.data/Data0001", []byte{2})
	if r := mustScan(t, x, Options{}); r.Modified != 1 || r.Reused != 1 {
		t.Fatal(r)
	}
	file := filepath.Join(root, "a")
	st, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file, 0600); err != nil {
		t.Fatal(err)
	}
	putFixture(t, root, "a", syntheticHeader(0x7000, 2))
	if err := os.Chtimes(file, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	if r := mustScan(t, x, Options{Full: true}); r.Modified != 1 || r.Reused != 0 {
		t.Fatal(r)
	}
	p, err := x.Query(t.Context(), Filter{})
	if err != nil || p.Total != 1 || p.Items[0].Disc != 2 || len(p.Items[0].Segments) != 2 {
		t.Fatal(p, err)
	}
}

func TestCatalogHardlink(t *testing.T) {
	root, data := t.TempDir(), t.TempDir()
	putFixture(t, root, "source", []byte("keep"))
	dir := filepath.Join(data, "library-index")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(root, "source"), filepath.Join(dir, "catalog.sqlite")); err != nil {
		t.Skip(err)
	}
	if _, err := Open(data, root); err == nil {
		t.Fatal("accepted linked database")
	}
}

func TestCompetingPublication(t *testing.T) {
	root, data := t.TempDir(), t.TempDir()
	putFixture(t, root, "a", syntheticHeader(2, 1))
	first := openFixture(t, data, root)
	second := openFixture(t, data, root)
	_, err := first.Scan(t.Context(), Options{Progress: func(Report) { mustScan(t, second, Options{}) }})
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("stale writer: %v", err)
	}
	if r, err := first.LastScan(t.Context()); err != nil || r.Generation != 1 {
		t.Fatal(r, err)
	}
}

func TestPrivateSQLiteFiles(t *testing.T) {
	data, root := t.TempDir(), t.TempDir()
	x := openFixture(t, data, root)
	dbPath := filepath.Join(data, "library-index", "catalog.sqlite")
	check := func(suffix string) {
		t.Helper()
		st, err := os.Lstat(dbPath + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if !st.Mode().IsRegular() || st.Mode().Perm() != 0600 {
			t.Fatalf("mode for catalog%s: %v", suffix, st.Mode())
		}
	}
	check("")
	if err := x.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dbPath, 0644); err != nil {
		t.Fatal(err)
	}
	x = openFixture(t, data, root)
	check("")
	for _, mode := range []string{"delete", "wal"} {
		var actual string
		if err := x.db.QueryRow("PRAGMA journal_mode=" + mode).Scan(&actual); err != nil || actual != mode {
			t.Fatal(actual, err)
		}
		tx, err := x.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec("UPDATE catalog SET generation=generation+1"); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if mode == "delete" {
			check("-journal")
		} else {
			check("-wal")
			check("-shm")
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		var result string
		if err := x.db.QueryRow("PRAGMA integrity_check").Scan(&result); err != nil || result != "ok" {
			t.Fatal(result, err)
		}
	}
}

func TestSegmentRewriteWithRestoredTime(t *testing.T) {
	root := t.TempDir()
	putFixture(t, root, "header", syntheticHeader(0x7000, 1))
	putFixture(t, root, "header.data/Data0000", []byte("old"))
	x := openFixture(t, t.TempDir(), root)
	mustScan(t, x, Options{})
	segment := filepath.Join(root, "header.data", "Data0000")
	st, err := os.Stat(segment)
	if err != nil {
		t.Fatal(err)
	}
	if changeNS(st) == 0 {
		t.Skip("platform lacks change timestamp")
	}
	if err = os.Chmod(segment, 0600); err != nil {
		t.Fatal(err)
	}
	putFixture(t, root, "header.data/Data0000", []byte("new"))
	if err = os.Chtimes(segment, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	r := mustScan(t, x, Options{})
	if r.Modified != 1 || r.Reused != 1 {
		t.Fatal(r)
	}
}

func TestMoveRequiresMatchingHeader(t *testing.T) {
	root := t.TempDir()
	putFixture(t, root, "a", syntheticHeader(2, 1))
	x := openFixture(t, t.TempDir(), root)
	mustScan(t, x, Options{})
	src, dst := filepath.Join(root, "a"), filepath.Join(root, "b")
	st, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(src, dst); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(dst, 0600); err != nil {
		t.Fatal(err)
	}
	putFixture(t, root, "b", syntheticHeader(2, 2))
	if err = os.Chtimes(dst, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	if r := mustScan(t, x, Options{}); r.Moved != 0 || r.Missing != 1 || r.Added != 1 {
		t.Fatal(r)
	}
}

func TestFullRescanExecutableRewrite(t *testing.T) {
	root := t.TempDir()
	b := make([]byte, 56)
	copy(b, "XEX2")
	be.PutUint32(b[20:], 1)
	be.PutUint32(b[24:], 0x40006)
	be.PutUint32(b[28:], 32)
	be.PutUint32(b[44:], 1)
	putFixture(t, root, "default.xex", b)
	x := openFixture(t, t.TempDir(), root)
	mustScan(t, x, Options{})
	p := filepath.Join(root, "default.xex")
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(p, 0600); err != nil {
		t.Fatal(err)
	}
	be.PutUint32(b[44:], 2)
	putFixture(t, root, "default.xex", b)
	if err = os.Chtimes(p, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	if r := mustScan(t, x, Options{Full: true}); r.Modified != 1 {
		t.Fatal(r)
	}
}

func TestRestoredPackageRefreshesHeader(t *testing.T) {
	root := t.TempDir()
	putFixture(t, root, "keep", []byte("keep"))
	putFixture(t, root, "package", syntheticHeader(2, 1))
	x := openFixture(t, t.TempDir(), root)
	mustScan(t, x, Options{})
	path := filepath.Join(root, "package")
	other := filepath.Join(filepath.Dir(root), filepath.Base(root)+"-held")
	if err := os.Rename(path, other); err != nil {
		t.Fatal(err)
	}
	if r := mustScan(t, x, Options{}); r.Missing != 1 {
		t.Fatal(r)
	}
	if err := os.Rename(other, path); err != nil {
		t.Fatal(err)
	}
	if r := mustScan(t, x, Options{}); r.Restored != 1 || r.Reused != 1 || r.Added != 0 {
		t.Fatal(r)
	}
	if p, err := x.Query(t.Context(), Filter{Missing: true}); err != nil || p.Total != 0 {
		t.Fatal(p, err)
	}
}
