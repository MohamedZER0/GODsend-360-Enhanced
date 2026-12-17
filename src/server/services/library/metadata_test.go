package library

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestMetadataAuthorityAndHints(t *testing.T) {
	root := t.TempDir()
	h := syntheticHeader(0xb0000, 0)
	be.PutUint32(h[0x35c:], 5)
	copy(h[0x32c:], "12345678901234567890")
	copy(h[0x971a:], "TUPD")
	be.PutUint32(h[0x971e:], 99)
	be.PutUint32(h[0x9722:], 100)
	copy(h[0x1611:], []byte{0, 'A', 0, 'B'})
	putFixture(t, root, "Cache/TU_A1", h)
	// Realistic TUPD encoding (live-verified): zero first word, packed
	// (TU<<8)|base second word, execution version = base version.
	real := syntheticHeader(0xb0000, 0)
	be.PutUint32(real[0x358:], 2)
	be.PutUint32(real[0x35c:], 2)
	copy(real[0x971a:], "TUPD")
	be.PutUint32(real[0x9722:], 0x1202) // TU18, base 2
	putFixture(t, root, "Cache/TU_real", real)
	// Packed word whose low byte disagrees with the execution base
	// version is not decodable evidence.
	bad := syntheticHeader(0xb0000, 0)
	be.PutUint32(bad[0x358:], 2)
	be.PutUint32(bad[0x35c:], 2)
	copy(bad[0x971a:], "TUPD")
	be.PutUint32(bad[0x9722:], 0x1203)
	putFixture(t, root, "Cache/TU_badpack", bad)
	putFixture(t, root, "Cache/TU_opaque", []byte("opaque"))
	putFixture(t, root, "truncated", h[:0x1700])
	unknown := syntheticHeader(2, 1)
	be.PutUint32(unknown[0x360:], 0)
	putFixture(t, root, "12345678/00000002/file", unknown)
	putFixture(t, root, "indie", syntheticHeader(0xe0000, 1))
	putFixture(t, root, "demo", syntheticHeader(0x80000, 1))
	items := inventory(t, root)
	tu := items["Cache/TU_A1"]
	if tu.Format != "STFS" || !tu.UpdateConfirmed || !tu.LegacyCache || tu.BaseVersion != 99 || tu.Version != 100 || tu.TUNumber != 100 || tu.Publisher != "AB" || tu.ContentID != "3132333435363738393031323334353637383930" || tu.ModifiedNS == 0 {
		t.Fatalf("bad metadata: %+v", tu)
	}
	if i := items["Cache/TU_real"]; !i.UpdateConfirmed || i.TUNumber != 18 || i.BaseVersion != 2 || i.Version != 2 {
		t.Fatalf("realistic TUPD: %+v", i)
	}
	if i := items["Cache/TU_badpack"]; i.UpdateConfirmed || i.TUNumber != 0 {
		t.Fatalf("mismatched packed TUPD confirmed: %+v", i)
	}
	if i := items["Cache/TU_opaque"]; !i.LegacyCache || i.UpdateConfirmed || i.Validation != "unsupported" {
		t.Fatalf("guessed update: %+v", i)
	}
	if i := items["12345678/00000002/file"]; i.TitleID != "" || i.TitleHint != "12345678" {
		t.Fatalf("trusted path: %+v", i)
	}
	if items["truncated"].Validation != "invalid" || items["indie"].Kind != "xblig" || items["demo"].Kind != "demo" {
		t.Fatalf("bad classification: %+v", items)
	}
}

func TestDeclaredSegmentsAndRevalidation(t *testing.T) {
	dir := t.TempDir()
	h := syntheticHeader(0x7000, 1)
	be.PutUint32(h[0x39d:], 2)
	be.PutUint64(h[0x3a1:], 4)
	putFixture(t, dir, "header", h)
	putFixture(t, dir, "header.data/Data0000", []byte("ab"))
	cached := inventory(t, dir)
	first := cached["header"]
	if first.Validation != "incomplete" || !slices.Contains(first.Issues, "segment-count") || !slices.Contains(first.Issues, "segment-size") {
		t.Fatalf("missing segments accepted: %+v", first)
	}
	putFixture(t, dir, "header.data/Data0001", []byte("cd"))
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	second, err := scanRoot(t.Context(), r, cached, nil)
	if err != nil || len(second) != 1 || second[0].Validation != "metadata-validated" || second[0].Fingerprint == first.Fingerprint {
		t.Fatalf("cached pair %+v: %v", second, err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "private"), filepath.Join(dir, "header.data/Data0002")); err != nil {
		t.Fatal(err)
	}
	if item := inventory(t, dir)["header"]; item.Validation != "invalid" || len(item.Segments) != 2 {
		t.Fatalf("link accepted: %+v", item)
	}
}

func TestExecutableAndDiscMetadata(t *testing.T) {
	root := t.TempDir()
	b := make([]byte, 56)
	copy(b, "XEX2")
	be.PutUint32(b[20:], 1)
	be.PutUint32(b[24:], 0x40006)
	be.PutUint32(b[28:], 32)
	copy(b[32:], syntheticHeader(2, 2)[0x354:0x36c])
	putFixture(t, root, "default.xex", b)
	be.PutUint32(b[28:], 0xffffffff)
	putFixture(t, root, "bad.xex", b)
	xbe := make([]byte, 512)
	copy(xbe, "XBEH")
	le.PutUint32(xbe[0x104:], 0x10000)
	le.PutUint32(xbe[0x118:], 0x10120)
	le.PutUint32(xbe[0x128:], 0x12345678)
	putFixture(t, root, "default.xbe", xbe)
	iso := make([]byte, 34*2048)
	copy(iso[65536:], "MICROSOFT*XBOX*MEDIA")
	le.PutUint32(iso[65536+20:], 33)
	le.PutUint32(iso[65536+24:], 2048)
	putFixture(t, root, "disc.iso", iso)
	items := inventory(t, root)
	if x := items["default.xex"]; x.Format != "XEX" || x.TitleID != "4E4D080B" || x.Disc != 2 || x.MediaID != "0ABC1234" {
		t.Fatal(x)
	}
	if x := items["default.xbe"]; x.Format != "XBE" || x.TitleID != "12345678" {
		t.Fatal(x)
	}
	if items["bad.xex"].Validation != "invalid" || items["disc.iso"].Validation != "structurally-valid" {
		t.Fatal(items)
	}
}

func TestTruncatedInstallerAndExecution(t *testing.T) {
	root := t.TempDir()
	h := syntheticHeader(0xb0000, 1)
	copy(h[0x971a:], "TUPD")
	be.PutUint32(h[0x340:], 0x971e)
	putFixture(t, root, "installer", h)
	be.PutUint32(h[0x340:], 0x8000)
	putFixture(t, root, "shortheader", h)
	h = syntheticHeader(0x7000, 1)
	h[0x379] = 0
	putFixture(t, root, "bad-descriptor", h)
	b := make([]byte, 55)
	copy(b, "XEX2")
	be.PutUint32(b[20:], 1)
	be.PutUint32(b[24:], 0x40006)
	be.PutUint32(b[28:], 32)
	putFixture(t, root, "truncated.xex", b)
	for _, i := range inventory(t, root) {
		if i.Validation != "invalid" || i.UpdateConfirmed {
			t.Fatal(i)
		}
	}
}
