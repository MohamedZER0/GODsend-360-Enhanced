package library

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Synthetic fixtures only: a minimal hand-built XDVDFS partition with a
// synthetic XEX2 executable. No real game data.

const (
	convTestTitle = 0x4e4d080b
	convTestMedia = 0x0abc1234
)

func convTestXEX() []byte {
	b := make([]byte, 512)
	copy(b, "XEX2")
	be.PutUint32(b[20:], 1)       // one optional header
	be.PutUint32(b[24:], 0x40006) // execution info key
	be.PutUint32(b[28:], 32)      // execution info offset
	be.PutUint32(b[32:], convTestMedia)
	be.PutUint32(b[36:], 3) // version
	be.PutUint32(b[40:], 1) // base version
	be.PutUint32(b[44:], convTestTitle)
	b[48], b[49], b[50], b[51] = 0, 0, 1, 1 // platform, type, disc, discs
	for i := 64; i < len(b); i++ {
		b[i] = byte(i)
	}
	return b
}

func convTestDataBin() []byte {
	b := make([]byte, 5000)
	for i := range b {
		b[i] = byte(i * 7)
	}
	return b
}

var convTestInner = []byte("hello from the subdir\n")

// convTestEntry encodes one directory entry sequentially (tree links zero,
// which the parser tolerates; the builder's AVL output is tested separately).
func convTestTable(entries []struct {
	name   string
	sector uint32
	size   uint32
	dir    bool
}) []byte {
	buf := make([]byte, convSectorSize)
	for i := range buf {
		buf[i] = 0xff
	}
	pos := 0
	for _, e := range entries {
		le.PutUint16(buf[pos:], 0)
		le.PutUint16(buf[pos+2:], 0)
		le.PutUint32(buf[pos+4:], e.sector)
		le.PutUint32(buf[pos+8:], e.size)
		buf[pos+12] = 0
		if e.dir {
			buf[pos+12] = convAttrDir
		}
		buf[pos+13] = byte(len(e.name))
		copy(buf[pos+14:], e.name)
		pos = (pos + 14 + len(e.name) + 3) &^ 3
	}
	return buf
}

type convTestISOOptions struct {
	dataName string // override data.bin name (traversal test)
	noExec   bool   // rename default.xex away
}

// convTestPartition builds the synthetic game partition. Layout (sectors):
// 0x20 volume descriptor, 0x21 root table, 0x22 default.xex, 0x23 data.bin
// (3 sectors), 0x26 sub table, 0x27 sub/inner.txt, then trailing padding
// sectors past the last used sector (0x28) up to 0x30.
func convTestPartition(opts convTestISOOptions) []byte {
	img := make([]byte, 0x30*convSectorSize)
	desc := img[0x20*convSectorSize:]
	copy(desc, convXDVDFSMagic)
	le.PutUint32(desc[20:], 0x21)
	le.PutUint32(desc[24:], convSectorSize)
	copy(desc[convSectorSize-20:], convXDVDFSMagic)

	xex := convTestXEX()
	data := convTestDataBin()
	execName := "default.xex"
	if opts.noExec {
		execName = "game.xex"
	}
	dataName := "data.bin"
	if opts.dataName != "" {
		dataName = opts.dataName
	}
	type entry = struct {
		name   string
		sector uint32
		size   uint32
		dir    bool
	}
	root := convTestTable([]entry{
		{"empty.dat", 0x28, 0, false}, // zero-size first entry
		{execName, 0x22, uint32(len(xex)), false},
		{dataName, 0x23, uint32(len(data)), false},
		{"sub", 0x26, convSectorSize, true},
	})
	copy(img[0x21*convSectorSize:], root)
	copy(img[0x22*convSectorSize:], xex)
	copy(img[0x23*convSectorSize:], data)
	sub := convTestTable([]entry{
		{"inner.txt", 0x27, uint32(len(convTestInner)), false},
		{"zero.bin", 0x28, 0, false},
	})
	copy(img[0x26*convSectorSize:], sub)
	copy(img[0x27*convSectorSize:], convTestInner)
	return img
}

func convTestWriteISO(t *testing.T, opts convTestISOOptions) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "disc.iso")
	if err := os.WriteFile(path, convTestPartition(opts), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

func convTestISOSource(path string) ConversionSource {
	return ConversionSource{
		Kind: "iso", Name: "Synthetic Game",
		Open: func() (*os.File, error) { return os.Open(path) },
	}
}

func convTestDest(t *testing.T) string {
	t.Helper()
	dest := filepath.Join(t.TempDir(), "out")
	if err := os.Mkdir(dest, 0755); err != nil {
		t.Fatal(err)
	}
	return dest
}

func convTestExpectedFiles() map[string][]byte {
	return map[string][]byte{
		"default.xex":   convTestXEX(),
		"data.bin":      convTestDataBin(),
		"empty.dat":     {},
		"sub/inner.txt": convTestInner,
		"sub/zero.bin":  {},
	}
}

func convTestCheckExtracted(t *testing.T, root string) {
	t.Helper()
	for rel, want := range convTestExpectedFiles() {
		got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read extracted %s: %v", rel, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("extracted %s differs (%d bytes, want %d)", rel, len(got), len(want))
		}
	}
}

// convTestGODSource builds a source from a GOD package written under dest.
func convTestGODSource(t *testing.T, dest string, result ConversionResult) ConversionSource {
	t.Helper()
	headerPath := filepath.Join(dest, filepath.FromSlash(result.OutputPath))
	dataDir := headerPath + ".data"
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	var segs []string
	for _, e := range entries {
		segs = append(segs, e.Name())
	}
	slices.Sort(segs)
	return ConversionSource{
		Kind: "god", Segments: segs,
		Open: func() (*os.File, error) { return os.Open(headerPath) },
		OpenSegment: func(name string) (*os.File, error) {
			return os.Open(filepath.Join(dataDir, name))
		},
	}
}

func convTestConvert(t *testing.T, src ConversionSource, route ConversionRoute) (string, ConversionResult) {
	t.Helper()
	dest := convTestDest(t)
	var lastDone, lastTotal int64
	result, err := Convert(t.Context(), src, route, dest, func(done, total int64) {
		if done < lastDone || done > total {
			t.Errorf("progress went backwards or past total: %d/%d after %d", done, total, lastDone)
		}
		lastDone, lastTotal = done, total
	})
	if err != nil {
		t.Fatalf("Convert %s: %v", route, err)
	}
	if lastTotal == 0 || lastDone != lastTotal {
		t.Fatalf("progress did not finish: %d/%d", lastDone, lastTotal)
	}
	if result.TitleID != "4E4D080B" || result.MediaID != "0ABC1234" || result.Disc != 1 || result.Discs != 1 {
		t.Fatalf("result identity wrong: %+v", result)
	}
	if result.SHA256 == "" || result.SHA256Kind == "" || result.SizeBytes == 0 {
		t.Fatalf("result missing hash/size: %+v", result)
	}
	return dest, result
}

func TestConversionRegistry(t *testing.T) {
	routes := ConversionRoutes()
	if len(routes) != 8 {
		t.Fatalf("want 8 routes, got %d", len(routes))
	}
	for _, r := range routes {
		if r.Route == RouteISOToZAR {
			if r.Available || r.UnavailableReason == "" || r.TargetFormat != FormatZAR {
				t.Fatalf("ZAR route must be unavailable with a reason: %+v", r)
			}
			continue
		}
		if !r.Available {
			t.Fatalf("route %s should be available", r.Route)
		}
	}
	iso := convTestWriteISO(t, convTestISOOptions{})
	_, err := Convert(t.Context(), convTestISOSource(iso), RouteISOToZAR, convTestDest(t), nil)
	var ce *ConversionError
	if !errors.As(err, &ce) || ce.Kind != ConvErrUnsupportedRoute {
		t.Fatalf("iso-to-zar error = %v, want unsupported_route", err)
	}
	_, err = Convert(t.Context(), convTestISOSource(iso), RouteGODToXEX, convTestDest(t), nil)
	if !errors.As(err, &ce) || ce.Kind != ConvErrUnsupportedRoute {
		t.Fatalf("kind mismatch error = %v, want unsupported_route", err)
	}
}

func TestConversionISOToGODAndBack(t *testing.T) {
	iso := convTestWriteISO(t, convTestISOOptions{})
	probe, err := ProbeConversionSource(convTestISOSource(iso))
	if err != nil {
		t.Fatal(err)
	}
	if probe.Format != FormatXISOTrimmed || probe.PartitionFormat != "XSF" ||
		probe.TitleID != "4E4D080B" || probe.FileCount != 5 ||
		probe.UsedBytes != 0x28*convSectorSize || len(probe.Routes) != 4 {
		t.Fatalf("bad probe: %+v", probe)
	}

	dest, result := convTestConvert(t, convTestISOSource(iso), RouteISOToGOD)
	if result.Format != FormatGOD || result.SHA256Kind != "god-header" || result.FileCount != 2 {
		t.Fatalf("bad GOD result: %+v", result)
	}
	wantHeader := "4E4D080B/00007000/0ABC1234"
	if result.OutputPath != wantHeader {
		t.Fatalf("header path = %s, want %s", result.OutputPath, wantHeader)
	}
	headerBytes, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(wantHeader)))
	if err != nil {
		t.Fatal(err)
	}
	if len(headerBytes) != convGODHeaderSize {
		t.Fatalf("header size %d", len(headerBytes))
	}
	// The catalog scanner must accept the programmatic header, including
	// exact declared segment count/bytes.
	segInfo, err := os.Stat(filepath.Join(dest, filepath.FromSlash(wantHeader+".data/Data0000")))
	if err != nil {
		t.Fatal(err)
	}
	item := Item{Path: wantHeader, Kind: "unknown", Size: int64(len(headerBytes))}
	item.packageMetadata(headerBytes)
	if item.Kind != "god" || item.Format != "SVOD" || item.TitleID != "4E4D080B" ||
		item.MediaID != "0ABC1234" || item.Name != "Synthetic Game" ||
		item.ExpectedSegments != 1 || item.ExpectedBytes != uint64(segInfo.Size()) ||
		len(item.Issues) != 0 {
		t.Fatalf("scanner rejects GOD header: %+v", item)
	}
	items, err := Scan(dest)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Validation != "metadata-validated" || len(items[0].Issues) != 0 {
		t.Fatalf("scan of GOD output: %+v", items)
	}
	if v, err := VerifyConversionOutput(dest, FormatGOD); err != nil || !v.Valid {
		t.Fatalf("verify GOD dir: %+v %v", v, err)
	}

	godSrc := convTestGODSource(t, dest, result)
	godProbe, err := ProbeConversionSource(godSrc)
	if err != nil {
		t.Fatal(err)
	}
	if godProbe.Format != FormatGOD || godProbe.SegmentCount != 1 ||
		godProbe.TitleID != "4E4D080B" || len(godProbe.Issues) != 0 || len(godProbe.Routes) != 2 {
		t.Fatalf("bad GOD probe: %+v", godProbe)
	}

	// GOD -> XEX: contents must match the original partition files.
	xexDest, xexResult := convTestConvert(t, godSrc, RouteGODToXEX)
	if xexResult.Format != FormatXEXExtracted || xexResult.FileCount != 5 ||
		xexResult.SHA256Kind != "manifest" {
		t.Fatalf("bad god-to-xex result: %+v", xexResult)
	}
	convTestCheckExtracted(t, filepath.Join(xexDest, filepath.FromSlash(xexResult.OutputPath)))

	// GOD -> ISO: partition at the XGD3 offset, probes back identically.
	isoDest, isoResult := convTestConvert(t, godSrc, RouteGODToISO)
	if isoResult.Format != FormatISOReconstructed {
		t.Fatalf("bad god-to-iso result: %+v", isoResult)
	}
	rebuilt := filepath.Join(isoDest, filepath.FromSlash(isoResult.OutputPath))
	st, err := os.Stat(rebuilt)
	if err != nil {
		t.Fatal(err)
	}
	// Stored partition is the trimmed used bytes, block-rounded by the
	// final partial block as stored.
	wantSize := int64(convXGD3Offset) + 0x28*convSectorSize
	if st.Size() != wantSize {
		t.Fatalf("reconstructed ISO size %d, want %d", st.Size(), wantSize)
	}
	rebuiltProbe, err := ProbeConversionSource(convTestISOSource(rebuilt))
	if err != nil {
		t.Fatal(err)
	}
	if rebuiltProbe.PartitionFormat != "XGD3" || rebuiltProbe.PartitionOffset != convXGD3Offset ||
		rebuiltProbe.TitleID != "4E4D080B" || rebuiltProbe.MediaID != "0ABC1234" {
		t.Fatalf("reconstructed ISO probe: %+v", rebuiltProbe)
	}
	// And it converts back to XEX with identical contents.
	backDest, backResult := convTestConvert(t, convTestISOSource(rebuilt), RouteISOToXEX)
	convTestCheckExtracted(t, filepath.Join(backDest, filepath.FromSlash(backResult.OutputPath)))
}

func TestConversionISOToXEXAndXISO(t *testing.T) {
	iso := convTestWriteISO(t, convTestISOOptions{})

	dest, result := convTestConvert(t, convTestISOSource(iso), RouteISOToXEX)
	convTestCheckExtracted(t, filepath.Join(dest, filepath.FromSlash(result.OutputPath)))

	dest, result = convTestConvert(t, convTestISOSource(iso), RouteISOToXISO)
	if result.Format != FormatXISOTrimmed || result.SizeBytes != 0x28*convSectorSize {
		t.Fatalf("bad xiso result: %+v", result)
	}
	xisoPath := filepath.Join(dest, filepath.FromSlash(result.OutputPath))
	probe, err := ProbeConversionSource(convTestISOSource(xisoPath))
	if err != nil {
		t.Fatal(err)
	}
	if probe.PartitionFormat != "XSF" || probe.UsedBytes != result.SizeBytes {
		t.Fatalf("xiso probe: %+v", probe)
	}
	if v, err := VerifyConversionOutput(xisoPath, FormatXISOTrimmed); err != nil || !v.Valid {
		t.Fatalf("verify xiso: %+v %v", v, err)
	}
}

func TestConversionXGD3Image(t *testing.T) {
	// Full-size layout: zero prefix, game partition at the XGD3 offset.
	path := filepath.Join(t.TempDir(), "xgd3.iso")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	partition := convTestPartition(convTestISOOptions{})
	if err := f.Truncate(convXGD3Offset + int64(len(partition))); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(partition, convXGD3Offset); err != nil {
		t.Fatal(err)
	}
	f.Close()
	probe, err := ProbeConversionSource(convTestISOSource(path))
	if err != nil {
		t.Fatal(err)
	}
	if probe.PartitionFormat != "XGD3" || probe.Format != FormatISOOriginal {
		t.Fatalf("xgd3 probe: %+v", probe)
	}
	dest, result := convTestConvert(t, convTestISOSource(path), RouteISOToXISO)
	if result.SizeBytes != 0x28*convSectorSize {
		t.Fatalf("xgd3 xiso size %d", result.SizeBytes)
	}
	_ = dest
}

func convTestMakeXEXDir(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "extracted")
	for rel, data := range convTestExpectedFiles() {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, "empty-dir"), 0755); err != nil {
		t.Fatal(err)
	}
	// Extra files to exercise the AVL tree and sector packing.
	for i := 0; i < 40; i++ {
		name := fmt.Sprintf("file-%02d-%s.dat", i, strings.Repeat("x", i%17))
		if err := os.WriteFile(filepath.Join(root, name), []byte{byte(i)}, 0644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestConversionXEXToXISOAndGOD(t *testing.T) {
	root := convTestMakeXEXDir(t)
	src := ConversionSource{Kind: "xex", RootDir: root, Name: "Synthetic Game"}
	probe, err := ProbeConversionSource(src)
	if err != nil {
		t.Fatal(err)
	}
	if probe.Format != FormatXEXExtracted || probe.FileCount != 45 || len(probe.Routes) != 2 {
		t.Fatalf("xex probe: %+v", probe)
	}

	dest, result := convTestConvert(t, src, RouteXEXToXISO)
	xisoPath := filepath.Join(dest, filepath.FromSlash(result.OutputPath))

	// The directory table must be a valid AVL tree for tree-walking
	// readers: every root entry reachable from offset 0 via left/right.
	img, err := os.ReadFile(xisoPath)
	if err != nil {
		t.Fatal(err)
	}
	rootSector := le.Uint32(img[0x20*convSectorSize+20:])
	table := img[int(rootSector)*convSectorSize:]
	seen := map[string]bool{}
	var visit func(off int)
	visit = func(off int) {
		nameLen := int(table[off+13])
		seen[string(table[off+14:off+14+nameLen])] = true
		if left := int(le.Uint16(table[off:])); left != 0 {
			visit(left * 4)
		}
		if right := int(le.Uint16(table[off+2:])); right != 0 {
			visit(right * 4)
		}
	}
	visit(0)
	// 3 root fixture files + sub + empty-dir + 40 extra = 45 root
	// entries; sub's children are not in the root table.
	if len(seen) != 45 || !seen["default.xex"] || !seen["empty-dir"] || !seen["sub"] {
		t.Fatalf("AVL traversal found %d root entries: %v", len(seen), seen)
	}

	// Round trip XISO -> XEX with identical contents.
	backDest, backResult := convTestConvert(t, convTestISOSource(xisoPath), RouteISOToXEX)
	extracted := filepath.Join(backDest, filepath.FromSlash(backResult.OutputPath))
	convTestCheckExtracted(t, extracted)
	if st, err := os.Stat(filepath.Join(extracted, "empty-dir")); err != nil || !st.IsDir() {
		t.Fatalf("empty dir not preserved: %v", err)
	}
	for i := 0; i < 40; i++ {
		name := fmt.Sprintf("file-%02d-%s.dat", i, strings.Repeat("x", i%17))
		got, err := os.ReadFile(filepath.Join(extracted, name))
		if err != nil || len(got) != 1 || got[0] != byte(i) {
			t.Fatalf("round-trip %s: %v %v", name, got, err)
		}
	}

	// XEX -> GOD, then GOD -> XEX.
	godDest, godResult := convTestConvert(t, src, RouteXEXToGOD)
	if godResult.Format != FormatGOD {
		t.Fatalf("xex-to-god result: %+v", godResult)
	}
	// Intermediate XISO must be gone.
	entries, err := os.ReadDir(godDest)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".intermediate") {
			t.Fatalf("intermediate left behind: %s", e.Name())
		}
	}
	godSrc := convTestGODSource(t, godDest, godResult)
	xexDest, xexResult := convTestConvert(t, godSrc, RouteGODToXEX)
	convTestCheckExtracted(t, filepath.Join(xexDest, filepath.FromSlash(xexResult.OutputPath)))
}

// convTestCopyGOD copies a written GOD package so a test can corrupt it.
func convTestCopyGOD(t *testing.T, dest string, result ConversionResult) (string, ConversionResult) {
	t.Helper()
	newDest := convTestDest(t)
	for _, rel := range result.Paths {
		src := filepath.Join(dest, filepath.FromSlash(rel))
		dst := filepath.Join(newDest, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	return newDest, result
}

func TestConversionCorruptSources(t *testing.T) {
	iso := convTestWriteISO(t, convTestISOOptions{})
	dest, result := convTestConvert(t, convTestISOSource(iso), RouteISOToGOD)

	expectKind := func(name string, src ConversionSource, route ConversionRoute, kind ConversionErrorKind) {
		t.Helper()
		out := convTestDest(t)
		_, err := Convert(t.Context(), src, route, out, nil)
		var ce *ConversionError
		if !errors.As(err, &ce) || ce.Kind != kind {
			t.Fatalf("%s: error = %v, want kind %s", name, err, kind)
		}
		if entries, _ := os.ReadDir(out); len(entries) != 0 {
			t.Fatalf("%s: partial output left in destination", name)
		}
	}

	// Truncated GOD segment.
	truncDest, truncResult := convTestCopyGOD(t, dest, result)
	seg := filepath.Join(truncDest, filepath.FromSlash(truncResult.OutputPath+".data/Data0000"))
	st, err := os.Stat(seg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(seg, st.Size()-100); err != nil {
		t.Fatal(err)
	}
	expectKind("truncated segment", convTestGODSource(t, truncDest, truncResult),
		RouteGODToXEX, ConvErrIncompleteSource)

	// Flipped data byte: hash verification must catch it.
	flipDest, flipResult := convTestCopyGOD(t, dest, result)
	seg = filepath.Join(flipDest, filepath.FromSlash(flipResult.OutputPath+".data/Data0000"))
	f, err := os.OpenFile(seg, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	// First data block sits after MHT + first SHT.
	var one [1]byte
	if _, err := f.ReadAt(one[:], 2*convGODBlockSize+100); err != nil {
		t.Fatal(err)
	}
	one[0] ^= 0xff
	if _, err := f.WriteAt(one[:], 2*convGODBlockSize+100); err != nil {
		t.Fatal(err)
	}
	f.Close()
	expectKind("bad hash", convTestGODSource(t, flipDest, flipResult),
		RouteGODToXEX, ConvErrCorruptSource)
	if v, err := VerifyConversionOutput(flipDest, FormatGOD); err != nil || !v.Valid {
		// Structural verification does not re-hash data blocks; the
		// failure surfaces when the package is used as a source.
		t.Fatalf("structural verify of flipped GOD: %+v %v", v, err)
	}

	// Traversal name in a directory table.
	travISO := convTestWriteISO(t, convTestISOOptions{dataName: "../evil"})
	expectKind("traversal name", convTestISOSource(travISO), RouteISOToXEX, ConvErrCorruptSource)

	// Missing executable.
	noExecISO := convTestWriteISO(t, convTestISOOptions{noExec: true})
	expectKind("missing default.xex", convTestISOSource(noExecISO), RouteISOToGOD, ConvErrUnsupportedSource)
	if _, err := ProbeConversionSource(convTestISOSource(noExecISO)); err == nil {
		t.Fatal("probe of exec-less image should fail")
	}

	// Not a disc image at all.
	junk := filepath.Join(t.TempDir(), "junk.iso")
	if err := os.WriteFile(junk, []byte("not a disc"), 0644); err != nil {
		t.Fatal(err)
	}
	expectKind("junk image", convTestISOSource(junk), RouteISOToXEX, ConvErrUnsupportedSource)

	// Extracted folder without an executable, and with a symlink.
	empty := t.TempDir()
	expectKind("xex dir without exec", ConversionSource{Kind: "xex", RootDir: empty},
		RouteXEXToXISO, ConvErrUnsupportedSource)
	linkDir := convTestMakeXEXDir(t)
	if err := os.Symlink(filepath.Join(linkDir, "data.bin"), filepath.Join(linkDir, "link.bin")); err != nil {
		t.Fatal(err)
	}
	expectKind("xex dir with symlink", ConversionSource{Kind: "xex", RootDir: linkDir},
		RouteXEXToXISO, ConvErrCorruptSource)

	// Cancellation and non-empty destination.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = Convert(ctx, convTestISOSource(iso), RouteISOToXEX, convTestDest(t), nil)
	var ce *ConversionError
	if !errors.As(err, &ce) || ce.Kind != ConvErrCancelled {
		t.Fatalf("cancelled error = %v", err)
	}
	nonEmpty := convTestDest(t)
	if err := os.WriteFile(filepath.Join(nonEmpty, "keep"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	_, err = Convert(t.Context(), convTestISOSource(iso), RouteISOToXEX, nonEmpty, nil)
	if !errors.As(err, &ce) || ce.Kind != ConvErrOutputInvalid {
		t.Fatalf("non-empty dest error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(nonEmpty, "keep")); err != nil {
		t.Fatal("existing destination content was touched")
	}
}

// TestConversionGODMultiSegmentLayout exercises segment layout derivation,
// the MHT chain link and the partition reader across a segment boundary
// with sparse segment files (a real two-segment package is ~170 MiB).
func TestConversionGODMultiSegmentLayout(t *testing.T) {
	dir := t.TempDir()
	exec := convExecInfo{TitleID: convTestTitle, MediaID: convTestMedia, Disc: 1, Discs: 1}
	// Segment 0 full, segment 1 holds 5000 data bytes in one subpart.
	segSizes := []int64{convGODFullPartSize, 2*convGODBlockSize + 5000}
	blockCount := uint64(convGODBlocksPerPart + 2)

	// MHTs: segment 1 has one SHT entry; segment 0 has 203 SHT entries
	// plus the chain entry digesting segment 1's MHT.
	var mht1 convHashList
	mht1.addBlock([]byte("sht"))
	var mht0 convHashList
	for i := 0; i < convGODSubsPerPart; i++ {
		mht0.addBlock([]byte{byte(i)})
	}
	mht0.addHash(mht1.digest())
	rootHash := mht0.digest()

	header := buildConvGODHeader(exec, "Synthetic", blockCount, segSizes, rootHash)
	headerPath := filepath.Join(dir, "0ABC1234")
	if err := os.WriteFile(headerPath, header, 0644); err != nil {
		t.Fatal(err)
	}
	dataDir := headerPath + ".data"
	if err := os.Mkdir(dataDir, 0755); err != nil {
		t.Fatal(err)
	}
	for i, size := range segSizes {
		p := filepath.Join(dataDir, fmt.Sprintf("Data%04d", i))
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(size); err != nil {
			t.Fatal(err)
		}
		mht := mht0
		if i == 1 {
			mht = mht1
		}
		if _, err := f.WriteAt(mht.buf[:], 0); err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	// Marker bytes straddling the partition segment boundary: last byte
	// of segment 0's data and first bytes of segment 1's data.
	boundary := int64(convGODBlocksPerPart) * convGODBlockSize
	seg0DataEnd := int64(convGODFullPartSize) - 1
	f0, err := os.OpenFile(filepath.Join(dataDir, "Data0000"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f0.WriteAt([]byte("AB"), seg0DataEnd-1); err != nil {
		t.Fatal(err)
	}
	f0.Close()
	f1, err := os.OpenFile(filepath.Join(dataDir, "Data0001"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f1.WriteAt([]byte("CD"), 2*convGODBlockSize); err != nil {
		t.Fatal(err)
	}
	f1.Close()

	src := ConversionSource{
		Kind: "god", Segments: []string{"Data0000", "Data0001"},
		Open: func() (*os.File, error) { return os.Open(headerPath) },
		OpenSegment: func(name string) (*os.File, error) {
			return os.Open(filepath.Join(dataDir, name))
		},
	}
	g, err := convOpenGODSource(src)
	if err != nil {
		t.Fatal(err)
	}
	if g.partitionSize != boundary+5000 {
		t.Fatalf("partition size %d, want %d", g.partitionSize, boundary+5000)
	}
	if err := g.verifyRootHash(); err != nil {
		t.Fatal(err)
	}
	reader := &convGODReader{g: g, curIdx: -1}
	defer reader.Close()
	buf := make([]byte, 4)
	if _, err := reader.ReadAt(buf, boundary-2); err != nil {
		t.Fatal(err)
	}
	if string(buf) != "ABCD" {
		t.Fatalf("cross-segment read = %q, want ABCD", buf)
	}
}
