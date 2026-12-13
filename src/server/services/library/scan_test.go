package library

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"unicode/utf16"
)

// Only the public metadata layout is simulated. These bytes are not signed packages.
func syntheticHeader(content uint32, disc byte) []byte {
	h := make([]byte, 0xA000)
	copy(h, "LIVE")
	binary.BigEndian.PutUint32(h[0x340:], uint32(len(h)))
	binary.BigEndian.PutUint32(h[0x344:], content)
	binary.BigEndian.PutUint32(h[0x348:], 2)
	binary.BigEndian.PutUint32(h[0x354:], 0x0abc1234)
	binary.BigEndian.PutUint32(h[0x360:], 0x4e4d080b)
	h[0x366], h[0x367] = disc, 2
	h[0x379] = 0x24 // STFS and SVOD descriptor length
	if content == 0x7000 {
		binary.BigEndian.PutUint32(h[0x3a9:], 1)
	}
	for i, u := range utf16.Encode([]rune("試験 🎮")) {
		binary.BigEndian.PutUint16(h[0x411+i*2:], u)
	}
	return h
}

func putFixture(t *testing.T, root, path string, data []byte) {
	t.Helper()
	p := filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0444); err != nil {
		t.Fatal(err)
	}
}

func inventory(t *testing.T, root string) map[string]Item {
	t.Helper()
	items, err := Scan(root)
	if err != nil {
		t.Fatal(err)
	}
	byPath := make(map[string]Item)
	for _, it := range items {
		if !filepath.IsLocal(it.Path) {
			t.Fatalf("nonlocal path %q", it.Path)
		}
		if _, ok := byPath[it.Path]; ok {
			t.Fatalf("duplicate record %q", it.Path)
		}
		byPath[it.Path] = it
	}
	return byPath
}

func TestScanNestedGOD(t *testing.T) {
	root := t.TempDir()
	const base = "Group/Game Name/4E4D080B/00007000/"
	for disc, key := range []string{"First", "Second"} {
		putFixture(t, root, base+key, syntheticHeader(0x7000, byte(disc+1)))
		putFixture(t, root, base+key+".data/Data0000", []byte("abc"))
		putFixture(t, root, base+key+".data/Data0001", []byte("defg"))
	}
	items := inventory(t, root)
	if len(items) != 2 {
		t.Fatalf("expected one record per disc, got %+v", items)
	}
	for disc, key := range []string{"First", "Second"} {
		it := items[base+key]
		if it.Kind != "god" || it.TitleID != "4E4D080B" || it.MediaID != "0ABC1234" || it.Name != "試験 🎮" || it.Disc != uint8(disc+1) || it.Discs != 2 || it.Size != 0xA000+7 || len(it.Issues) > 0 {
			t.Errorf("disc %d: %+v", disc+1, it)
		}
		got, err := os.ReadFile(filepath.Join(root, base+key))
		if err != nil || !bytes.Equal(got, syntheticHeader(0x7000, byte(disc+1))) {
			t.Errorf("source changed: %v", err)
		}
	}
}

func TestScanKinds(t *testing.T) {
	root := t.TempDir()
	expected := map[string]string{"deep/disc.ISO": "iso", "deep/default.XeX": "xex"}
	putFixture(t, root, "deep/disc.ISO", []byte("image"))
	putFixture(t, root, "deep/default.XeX", []byte("XEX2"))
	for content, kind := range map[uint32]string{1: "save", 2: "dlc", 0x9000: "avatar", 0x20000: "picture", 0x30000: "theme", 0xb0000: "update", 0xc0000: "trailer", 0xd0000: "xbla"} {
		path := fmt.Sprintf("4E4D080B/%08X/package", content)
		putFixture(t, root, path, syntheticHeader(content, 1))
		expected[path] = kind
	}
	items := inventory(t, root)
	for path, kind := range expected {
		it := items[path]
		if it.Kind != kind || (kind == "save" && !it.Sensitive) {
			t.Errorf("%s: want %s, got %+v", path, kind, it)
		}
	}
}

func TestScanBrokenAndRepeatedPackages(t *testing.T) {
	root := t.TempDir()
	const dir = "4E4D080B/00007000/"
	for _, key := range []string{"alone", "gap", "a", "b"} {
		putFixture(t, root, dir+key, syntheticHeader(0x7000, 1))
	}
	for _, key := range []string{"orphan", "gap", "a", "b"} {
		putFixture(t, root, dir+key+".data/Data0000", []byte("data"))
	}
	putFixture(t, root, dir+"gap.data/Data0002", []byte("gap"))
	putFixture(t, root, dir+"truncated", []byte("LIVE"))
	items := inventory(t, root)
	for key, issue := range map[string]string{"alone": "missing-data", "gap": "missing-segment", "truncated": "malformed"} {
		if !slices.Contains(items[dir+key].Issues, issue) {
			t.Errorf("%s: want %s, got %+v", key, issue, items[dir+key])
		}
	}
	if !slices.Contains(items[dir+"orphan.data"].Issues, "missing-header") && !slices.Contains(items[dir+"orphan"].Issues, "missing-header") {
		t.Errorf("missing orphan report: %+v", items)
	}
	if !slices.Contains(items[dir+"a"].Issues, "duplicate-candidate") && !slices.Contains(items[dir+"b"].Issues, "duplicate-candidate") {
		t.Error("identical packages not flagged")
	}
}

func TestScanDoesNotFollowLinks(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	putFixture(t, outside, "private.iso", []byte("private"))
	for link, target := range map[string]string{"directory": outside, "alias.iso": filepath.Join(outside, "private.iso"), "cycle": root} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	if items := inventory(t, root); len(items) != 0 {
		t.Fatalf("links were inventoried: %+v", items)
	}
	if _, err := Scan(filepath.Join(root, "missing")); err == nil {
		t.Error("missing root should fail")
	}
}

func TestScanConflictsAndSensitiveContent(t *testing.T) {
	root := t.TempDir()
	const conflict = "BAD00001/00000001/file"
	update := syntheticHeader(0xb0000, 1)
	copy(update, "PIRS")
	binary.BigEndian.PutUint32(update[0x358:], 0x01020304)
	putFixture(t, root, conflict, update)
	profileBound := syntheticHeader(2, 1)
	copy(profileBound, "CON ")
	binary.BigEndian.PutUint64(profileBound[0x371:], 42)
	putFixture(t, root, "bound", profileBound)
	putFixture(t, root, "unknown", syntheticHeader(0xdeadbeef, 1))
	items := inventory(t, root)
	it := items[conflict]
	if !it.Sensitive || it.Version != 0x01020304 || it.Kind != "update" || !slices.Contains(it.Issues, "type-conflict") || !slices.Contains(it.Issues, "title-conflict") {
		t.Errorf("metadata mismatch: %+v", it)
	}
	if !items["bound"].Sensitive {
		t.Error("profile-bound content must remain sensitive")
	}
	if !slices.Contains(items["unknown"].Issues, "unsupported") {
		t.Error("unrecognized package type must be flagged")
	}
}

func TestScanDataNamesAndPrivatePaths(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"assets.data", "...data", "..data", "00000001/nested"} {
		putFixture(t, root, dir+"/disc.iso", nil)
	}
	putFixture(t, root, "truncated", syntheticHeader(0x60000, 1)[:0x348])
	putFixture(t, root, "original", syntheticHeader(0x5000, 1))
	items := inventory(t, root)
	if len(items) != 6 || !items["00000001/nested/disc.iso"].Sensitive || !items["truncated"].Sensitive || items["original"].Kind != "xbox-title" {
		t.Fatalf("bad inventory: %+v", items)
	}
	for _, dir := range []string{"assets.data", "...data", "..data"} {
		if items[dir+"/disc.iso"].Kind != "iso" {
			t.Errorf("lost content under %s", dir)
		}
	}
}
