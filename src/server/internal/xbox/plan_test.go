package xbox

import (
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"godsend/services/library"
)

func TestPreviewSelectedPackages(t *testing.T) {
	root := t.TempDir()
	ctx := t.Context()
	write := func(name string, b []byte) {
		p := filepath.Join(root, "private-local-dir", name)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for n, name := range []string{"A", "B", "C", "broken", "private", "update"} {
		h := make([]byte, 0xA000)
		copy(h, "LIVE")
		put := func(offset int, value uint32) { binary.BigEndian.PutUint32(h[offset:], value) }
		put(0x340, uint32(len(h)))
		put(0x344, 0x7000)
		put(0x354, 42)
		put(0x358, 1)
		put(0x360, 0xABCDE123)
		put(0x3a9, 1)
		h[0x379] = 0x24
		h[0x366], h[0x367] = byte(n%2+1), 2
		if n == 2 {
			put(0x354, 43)
		}
		if n == 4 {
			h[0x371] = 1
		}
		if n == 5 {
			put(0x344, 0xB0000)
			put(0x3a9, 0)
			copy(h[0x971a:], "TUPD")
			put(0x971e, 1)
			put(0x9722, 2)
		} else if n != 3 {
			write(name+".data/Data0000", []byte("segment"))
		}
		write(name, h)
	}
	idx, err := library.Open(t.TempDir(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err = idx.Scan(ctx, library.Options{}); err != nil {
		t.Fatal(err)
	}
	inv := Inventory{Drives: []Drive{{Name: "Hdd1"}}}
	rows, err := Compare(ctx, idx, inv)
	if err != nil || len(rows) != 5 {
		t.Fatalf("%+v %v", rows, err)
	}
	page, err := idx.Query(ctx, library.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	id := map[string]int64{}
	for _, r := range page.Items {
		id[filepath.Base(r.Path)] = r.ID
	}
	for _, bad := range [][]int64{nil, {0}, {-1}, {999}, {id["private"]}, {id["broken"]}, {id["A"], id["A"]}} {
		if _, err := Preview(ctx, idx, inv, "Hdd1", bad); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
	preview := func(names ...string) Plan {
		var ids []int64
		for _, name := range names {
			ids = append(ids, id[name])
		}
		p, err := Preview(ctx, idx, inv, "Hdd1", ids)
		if err != nil {
			t.Fatalf("%v %v", names, err)
		}
		return p
	}
	p := preview("A", "B", "update")
	if len(p.Blockers) != 0 || p.Items[0].Disc != 1 || p.Items[1].Disc != 2 || p.Items[2].Compatibility != "compatible" || p.TotalBytes != 3*0xA000+14 {
		t.Fatalf("%+v", p)
	}
	encoded, _ := json.Marshal(p)
	if strings.Contains(string(encoded), "private-local-dir") {
		t.Fatal("source path exposed")
	}
	if preview("C", "update").Items[1].Compatibility != "incompatible" {
		t.Fatal("different edition")
	}
	if preview("A", "C", "update").Items[2].Compatibility != "unknown" {
		t.Fatal("ambiguous edition")
	}
	if p := preview("update"); len(p.Blockers) == 0 || p.Items[0].Compatibility != "unknown" {
		t.Fatal("unmatched update")
	}
	if _, err := Preview(ctx, idx, inv, "../Hdd1", []int64{id["A"]}); err == nil {
		t.Fatal("drive traversal")
	}
	write("A.data/Data0000", []byte("changed"))
	if _, err := Preview(ctx, idx, inv, "Hdd1", []int64{id["A"]}); err == nil {
		t.Fatal("changed segment")
	}
	if err := os.Remove(filepath.Join(root, "private-local-dir", "B")); err != nil {
		t.Fatal(err)
	}
	if _, err := Preview(ctx, idx, inv, "Hdd1", []int64{id["B"]}); err == nil {
		t.Fatal("deleted source")
	}
}

func TestPlanConflictsAndEvidence(t *testing.T) {
	it := library.Item{ID: 1, Path: "test/Foo", TitleID: "ABCDEF01", ContentType: "00000002", Kind: "dlc", MediaID: "12345678", ContentID: strings.Repeat("1", 40), Format: "STFS", Validation: "metadata-validated", Size: 10}
	small := int64(9)
	d := Drive{Name: "Hdd1", FreeBytes: &small}
	e := Item{Drive: d.Name, Path: strings.ToLower(destination(it)), TitleID: it.TitleID, ContentType: it.ContentType, Size: it.Size}
	inv := Inventory{Drives: []Drive{d}}
	check := func(status string) {
		t.Helper()
		if got := observe(inv, "").compare(it).Status; got != status {
			t.Errorf("%s != %s", got, status)
		}
	}
	check("missing")
	inv.Items = []Item{e}
	check("unknown")
	p, err := plan(d, observe(inv, d.Name), []library.Item{it})
	if err != nil || len(p.Blockers) != 2 {
		t.Fatalf("occupied and insufficient capacity %+v %v", p, err)
	}
	inv.Items[0].Size++
	check("conflict")
	inv.Items[0].Partial = true
	check("partial")
	e.MediaID, e.ContentID = it.MediaID, it.ContentID
	inv.Items[0] = e
	check("installed")
	inv.Items[0].MediaID = "00000001"
	check("conflict")
	other := it
	other.Path = "other/FOO"
	other.ID = 2
	d.FreeBytes = nil
	p, err = plan(d, observe(Inventory{}, d.Name), []library.Item{it, other})
	if err != nil || len(p.Blockers) != 1 {
		t.Fatal("case collision")
	}
	it.Path = "test/.."
	if destination(it) != "" {
		t.Fatal("traversal")
	}
}
