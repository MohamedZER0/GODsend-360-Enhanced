package library

import (
	"database/sql"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestGameAssociations(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	for n, path := range []string{"standard/Disc1", "standard/Disc2", "special/Disc1"} {
		h := syntheticHeader(0x7000, byte(1+n%2))
		binary.BigEndian.PutUint32(h[0x358:], 1)
		if n == 2 {
			binary.BigEndian.PutUint32(h[0x354:], 7)
		}
		putFixture(t, root, path, h)
		putFixture(t, root, path+".data/Data0000", []byte("segment"))
	}
	for n, path := range []string{"Cache/TU_example", "4E4D080B/000B0000/modern", "installer"} {
		h := syntheticHeader(0xb0000, 1)
		if n != 2 {
			copy(h[0x971a:], "TUPD")
			// Realistic packed encoding: (TU<<8)|base, zero first word.
			binary.BigEndian.PutUint32(h[0x9722:], uint32(n+2)<<8|1)
		}
		binary.BigEndian.PutUint32(h[0x358:], 1)
		binary.BigEndian.PutUint32(h[0x35c:], 1)
		putFixture(t, root, path, h)
	}
	putFixture(t, root, "extras/DLC", syntheticHeader(2, 1))
	putFixture(t, root, "extras/Saved", syntheticHeader(1, 1))
	other := syntheticHeader(2, 1)
	binary.BigEndian.PutUint32(other[0x360:], 0xabcdef01)
	putFixture(t, root, "extras/other", other)
	idx, err := Open(t.TempDir(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err = idx.Scan(ctx, Options{}); err != nil {
		t.Fatal(err)
	}
	g, err := idx.Game(ctx, "4e4d080b")
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Bases) != 3 || len(g.Related) != 5 || len(g.Matches) != 9 || !slices.Equal(g.UpdateVersions, []uint32{2, 3}) {
		t.Fatalf("unexpected relationships: %+v", g)
	}
	seen := map[int64]bool{}
	for _, item := range append(g.Bases, g.Related...) {
		if item.ID == 0 || seen[item.ID] || item.TitleID != g.TitleID {
			t.Fatalf("lost package identity: %+v", item)
		}
		seen[item.ID] = true
	}
	if !slices.ContainsFunc(g.Related, func(it Item) bool { return it.Kind == "dlc" && it.Path == "extras/DLC" }) || !slices.ContainsFunc(g.Related, func(it Item) bool { return it.Sensitive && it.Kind == "save" }) {
		t.Errorf("missing related content: %+v", g.Related)
	}
	results := map[string]int{}
	for _, m := range g.Matches {
		results[m.Compatibility]++
	}
	if results["compatible"] != 4 || results["incompatible"] != 2 || results["unknown"] != 3 {
		t.Errorf("matches: %+v", g.Matches)
	}
	if _, err = idx.Game(ctx, ""); err == nil {
		t.Fatal("accepted unidentified group")
	}
	if _, err = idx.Game(ctx, "11111111"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("unknown title: %v", err)
	}
}

func TestQueryReports(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	for _, file := range []string{"a", "b"} {
		putFixture(t, root, file, syntheticHeader(2, 1))
	}
	putFixture(t, root, "missing-data", syntheticHeader(0x7000, 1))
	idx, err := Open(t.TempDir(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err = idx.Scan(ctx, Options{}); err != nil {
		t.Fatal(err)
	}
	stats, err := idx.Stats(ctx)
	if err != nil || stats.Packages != 3 || stats.Duplicates != 2 || stats.Incomplete != 1 || stats.Titles != 1 || stats.Bytes != 3*0xa000 || stats.ByKind["dlc"] != 2 {
		t.Fatalf("unexpected stats: %+v %v", stats, err)
	}
	page, err := idx.Query(ctx, Filter{TitleID: "4e4d080b", Kind: "dlc", Format: "stfs", ContentType: "00000002", Search: "試験", Validation: "duplicate-candidate", Sort: "path", Desc: true, Offset: 1, Limit: 1})
	if err != nil || page.Total != 2 || len(page.Items) != 1 || page.Items[0].Path != "a" {
		t.Fatalf("filtered result: %+v %v", page, err)
	}
	for _, f := range []Filter{{Sort: "size; DROP TABLE packages"}, {Limit: 501}, {Offset: -1}} {
		if _, err = idx.Query(ctx, f); err == nil {
			t.Fatalf("accepted %+v", f)
		}
	}
	if p, err := idx.Query(ctx, Filter{Search: "%' OR 1=1 --"}); err != nil || p.Total != 0 {
		t.Errorf("bad literal search: %+v %v", p, err)
	}
	if p, err := idx.Query(ctx, Filter{Validation: "incomplete"}); err != nil || p.Total != 1 {
		t.Errorf("incomplete report: %+v %v", p, err)
	}
	if err = os.Remove(filepath.Join(root, "a")); err != nil {
		t.Fatal(err)
	}
	if _, err = idx.Scan(ctx, Options{}); err != nil {
		t.Fatal(err)
	}
	if p, err := idx.Query(ctx, Filter{Missing: true}); err != nil || p.Total != 1 || len(p.Items) != 1 || p.Items[0].Path != "a" {
		t.Errorf("missing report: %+v %v", p, err)
	}
	if s, err := idx.Stats(ctx); err != nil || s.Packages != 2 || s.Duplicates != 0 || s.Missing != 1 {
		t.Errorf("stale report: %+v %v", s, err)
	}
}

func TestCompatibilityRequiresEvidence(t *testing.T) {
	base := Item{Kind: "god", MediaID: "12345678", TitleID: "ABCDEF12", Version: 4, Validation: "metadata-validated"}
	update := base
	update.Kind = "update"
	update.UpdateConfirmed = true
	update.Version = 5
	for _, tc := range []struct {
		version       uint32
		media, status string
	}{
		{0, base.MediaID, "unknown"}, {4, "", "unknown"}, {3, base.MediaID, "incompatible"}, {4, "11223344", "incompatible"}, {4, base.MediaID, "compatible"},
	} {
		update.BaseVersion, update.MediaID = tc.version, tc.media
		if got, reason := compatibility(base, update); got != tc.status {
			t.Errorf("%+v: %s (%s)", tc, got, reason)
		}
	}
	// TU1 targeting base version 4 is compatible even though 1 < 4.
	update.BaseVersion, update.MediaID, update.TUNumber, update.Version = 4, base.MediaID, 1, 4
	if got, reason := compatibility(base, update); got != "compatible" {
		t.Errorf("TU1/base4: %s (%s)", got, reason)
	}
	update.TUNumber, update.Version = 0, 0
	if got, _ := compatibility(base, update); got != "unknown" {
		t.Errorf("missing TU number: %s", got)
	}
	base.Validation = "incomplete"
	if got, _ := compatibility(base, update); got != "unknown" {
		t.Errorf("incomplete base: %s", got)
	}
}

func TestUnknownUpdateEvidence(t *testing.T) {
	for _, media := range []string{"", "00000000", "FFFFFFFF", "not-an-id"} {
		base := Item{TitleID: "ABCDE012", MediaID: media, Version: 1, Validation: "metadata-validated"}
		update := base
		update.UpdateConfirmed = true
		update.BaseVersion = 1
		update.Version = 2
		if result, _ := compatibility(base, update); result != "unknown" {
			t.Errorf("media %q: %s", media, result)
		}
	}
}

func TestBrowsePrivacy(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	putFixture(t, root, "private-location/public", syntheticHeader(2, 1))
	putFixture(t, root, "00000001/private-location/profile-copy", syntheticHeader(2, 1))
	putFixture(t, root, "save", syntheticHeader(1, 1))
	putFixture(t, root, "profile", syntheticHeader(0x10000, 1))
	idx, err := Open(t.TempDir(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err = idx.Scan(ctx, Options{}); err != nil {
		t.Fatal(err)
	}
	page, err := idx.Browse(ctx, Filter{Limit: 1})
	if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].Validation != "metadata-validated" || len(page.Items[0].Issues) != 0 {
		t.Fatalf("visible page %+v %v", page, err)
	}
	for _, f := range []Filter{{IssuesOnly: true}, {Search: "private-location"}, {Kind: "save"}, {Validation: "duplicate-candidate"}} {
		p, err := idx.Browse(ctx, f)
		if err != nil || p.Total != 0 {
			t.Errorf("private match %+v %v", p, err)
		}
	}
	if _, err := idx.Browse(ctx, Filter{Sort: "path"}); err == nil {
		t.Error("path ordering allowed")
	}
	stats, err := idx.BrowseStats(ctx)
	if err != nil || stats.Packages != 1 || stats.Titles != 1 || stats.Duplicates != 0 || stats.Bytes != 0xa000 || len(stats.ByKind) != 1 {
		t.Errorf("private stats %+v %v", stats, err)
	}
	g, err := idx.BrowseGame(ctx, "4e4d080b")
	if err != nil || len(g.Related) != 1 || g.Related[0].Sensitive {
		t.Errorf("game: %+v %v", g, err)
	}
	all, err := idx.Query(ctx, Filter{})
	if err != nil || all.Total != 4 {
		t.Fatalf("internal query %+v %v", all, err)
	}
	for _, it := range all.Items {
		if it.Sensitive {
			if _, _, err := idx.BrowsePackage(ctx, it.ID); !errors.Is(err, sql.ErrNoRows) {
				t.Errorf("private package accessible %d: %v", it.ID, err)
			}
		}
	}
}
