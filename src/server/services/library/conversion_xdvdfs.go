package library

// XDVDFS game-partition handling: disc-image partition detection, strict
// directory-table parsing, executable metadata, extraction, trimming and
// building a fresh XDVDFS image from an extracted folder.
//
// Disc layout: a game partition is an XDVDFS volume of 2048-byte sectors.
// The volume descriptor lives at sector 0x20 and points at the root
// directory table. Directory entries are 14 bytes plus the name, 4-byte
// aligned, packed into sectors with 0xFF padding; the first two uint16
// fields are left/right AVL subtree offsets (in 4-byte units, 0 = none)
// so tree-walking readers such as extract-xiso can traverse the table.
// This parser reads entries sequentially (which also tolerates tables
// whose tree links are absent) but validates names, extents and counts
// strictly. The builder writes a proper balanced tree with the root entry
// at offset 0, matching what tree-walking readers expect.

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	convSectorSize  = 2048
	convVolDescSec  = 0x20
	convXDVDFSMagic = "MICROSOFT*XBOX*MEDIA"
	convAttrDir     = 0x10
	convXEXExecKey  = 0x00040006
	convXGD3Offset  = 0x02080000
)

// Game-partition offsets by disc format. Detection prefers a partition
// whose root actually contains default.xex/default.xbe, so the video
// partition of a full XGD image (also XDVDFS, at offset 0) is not
// mistaken for the game partition.
var convPartitionOffsets = []struct {
	name   string
	offset int64
}{
	{"XGD3", 0x02080000},
	{"XGD2", 0x0fd90000},
	{"XGD1", 0x18300000},
	{"XSF", 0},
}

// convPartition is a random-access view of one game partition.
type convPartition interface {
	io.ReaderAt
	Size() int64
}

// convFilePartition views a partition inside a disc image file.
type convFilePartition struct {
	f    *os.File
	off  int64
	size int64
}

func (p *convFilePartition) Size() int64 { return p.size }

func (p *convFilePartition) ReadAt(b []byte, off int64) (int, error) {
	if off < 0 {
		return 0, convErr(ConvErrCorruptSource, "negative partition offset %d", off)
	}
	if off >= p.size {
		return 0, io.EOF
	}
	if int64(len(b)) > p.size-off {
		b = b[:p.size-off]
	}
	n, err := p.f.ReadAt(b, p.off+off)
	if n < len(b) && err == nil {
		err = io.EOF
	}
	return n, err
}

// convExecInfo is the identity read from default.xex (XEX2) or
// default.xbe (Original Xbox XBE).
type convExecInfo struct {
	TitleID     uint32
	MediaID     uint32
	Version     uint32
	BaseVersion uint32
	Platform    byte
	ExecType    byte
	Disc        byte
	Discs       byte
	Original    bool // XBE / Original Xbox
}

func (e convExecInfo) titleHex() string { return fmt.Sprintf("%08X", e.TitleID) }
func (e convExecInfo) mediaHex() string { return fmt.Sprintf("%08X", e.MediaID) }

// convDisc is a parsed game partition.
type convDisc struct {
	part            convPartition
	partitionFormat string
	partitionOffset int64
	fileSize        int64 // whole image size (== partition size for GOD)
	root            *convXNode
	exec            convExecInfo
	usedBytes       int64 // partition bytes up to the last used sector
	fileCount       int
}

// convXNode is one XDVDFS entry. For directories Size is the directory
// table size in bytes and Children holds the parsed entries.
type convXNode struct {
	Name     string
	Dir      bool
	Sector   uint32
	Size     uint32
	Children []*convXNode
}

// convParseExec parses XEX2 or XBE header bytes (at most convExecReadMax).
func convParseExec(data []byte) (convExecInfo, error) {
	if len(data) >= 4 && string(data[:4]) == "XBEH" {
		if len(data) < 0x11c {
			return convExecInfo{}, convErr(ConvErrCorruptSource, "default.xbe header too short (%d bytes)", len(data))
		}
		certOff := int64(le.Uint32(data[0x118:])) - int64(le.Uint32(data[0x104:]))
		if certOff < 0x11c || certOff+12 > int64(len(data)) {
			return convExecInfo{}, convErr(ConvErrCorruptSource, "default.xbe certificate offset out of range")
		}
		title := le.Uint32(data[certOff+8:])
		if title == 0 {
			return convExecInfo{}, convErr(ConvErrCorruptSource, "default.xbe has no title ID")
		}
		// XBE carries no media ID; GOD naming uses the title ID instead.
		return convExecInfo{TitleID: title, MediaID: title, Disc: 1, Discs: 1, Original: true}, nil
	}
	if len(data) < 24 || string(data[:4]) != "XEX2" {
		return convExecInfo{}, convErr(ConvErrCorruptSource, "default.xex is missing the XEX2 magic")
	}
	count := be.Uint32(data[20:])
	if count > uint32((len(data)-24)/8) {
		return convExecInfo{}, convErr(ConvErrCorruptSource, "default.xex optional-header count %d out of range", count)
	}
	for i := uint32(0); i < count; i++ {
		pos := 24 + int(i)*8
		if be.Uint32(data[pos:]) != convXEXExecKey {
			continue
		}
		off := int64(be.Uint32(data[pos+4:]))
		if off < int64(24+count*8) || off+20 > int64(len(data)) {
			return convExecInfo{}, convErr(ConvErrCorruptSource,
				"default.xex execution-info offset 0x%X out of range", off)
		}
		d := data[off:]
		exec := convExecInfo{
			MediaID: be.Uint32(d[0:]), Version: be.Uint32(d[4:]),
			BaseVersion: be.Uint32(d[8:]), TitleID: be.Uint32(d[12:]),
			Platform: d[16], ExecType: d[17], Disc: d[18], Discs: d[19],
		}
		if exec.TitleID == 0 {
			return convExecInfo{}, convErr(ConvErrCorruptSource, "default.xex has no title ID")
		}
		if exec.Discs == 0 {
			exec.Disc, exec.Discs = 1, 1
		} else if exec.Disc == 0 {
			exec.Disc = 1
		}
		if exec.Disc > exec.Discs {
			return convExecInfo{}, convErr(ConvErrCorruptSource,
				"default.xex disc %d of %d is impossible", exec.Disc, exec.Discs)
		}
		return exec, nil
	}
	return convExecInfo{}, convErr(ConvErrCorruptSource,
		"default.xex has no execution-info optional header (0x40006)")
}

// convReadExec reads and parses the executable at a root entry.
func convReadExec(part convPartition, entry *convXNode) (convExecInfo, error) {
	n := min(int64(entry.Size), convExecReadMax)
	if n < 24 {
		return convExecInfo{}, convErr(ConvErrCorruptSource, "%s is too small (%d bytes)", entry.Name, entry.Size)
	}
	buf := make([]byte, n)
	read, err := part.ReadAt(buf, int64(entry.Sector)*convSectorSize)
	if int64(read) < n {
		if err != nil && !errors.Is(err, io.EOF) {
			return convExecInfo{}, convWrap(ConvErrIO, err, "read %s", entry.Name)
		}
		return convExecInfo{}, convErr(ConvErrIncompleteSource, "%s is truncated", entry.Name)
	}
	return convParseExec(buf)
}

// convVolDesc reads the volume descriptor of a partition.
func convVolDesc(part convPartition) (rootSector, rootSize uint32, err error) {
	if part.Size() < (convVolDescSec+1)*convSectorSize {
		return 0, 0, convErr(ConvErrUnsupportedSource, "image too small for an XDVDFS volume descriptor")
	}
	var desc [28]byte
	read, err := part.ReadAt(desc[:], convVolDescSec*convSectorSize)
	if read < len(desc) {
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, 0, convWrap(ConvErrIO, err, "read volume descriptor")
		}
		return 0, 0, convErr(ConvErrIncompleteSource, "volume descriptor is truncated")
	}
	if string(desc[:20]) != convXDVDFSMagic {
		return 0, 0, convErr(ConvErrUnsupportedSource, "no XDVDFS volume descriptor")
	}
	rootSector, rootSize = le.Uint32(desc[20:]), le.Uint32(desc[24:])
	if rootSize < 14 || rootSize > convMaxDirTable {
		return 0, 0, convErr(ConvErrCorruptSource, "root directory table size %d out of range", rootSize)
	}
	if err := convCheckExtent(part.Size(), rootSector, rootSize, "root directory table"); err != nil {
		return 0, 0, err
	}
	return rootSector, rootSize, nil
}

func convCheckExtent(partSize int64, sector, size uint32, what string) error {
	start := int64(sector) * convSectorSize
	if size == 0 {
		if start > partSize {
			return convErr(ConvErrCorruptSource, "%s starts past the end of the partition", what)
		}
		return nil
	}
	if start+int64(size) > partSize {
		return convErr(ConvErrIncompleteSource,
			"%s extent [%d,%d) exceeds partition size %d", what, start, start+int64(size), partSize)
	}
	return nil
}

type convDirEntry struct {
	sector uint32
	size   uint32
	attrs  byte
	name   string
}

// convReadDirTable parses one directory table strictly. Entries are read
// sector by sector; a sector tail of all-0xFF or all-zero bytes is padding.
// A zero-size file is a real entry, not a terminator.
func convReadDirTable(part convPartition, sector, size uint32) ([]convDirEntry, error) {
	if size == 0 {
		return nil, nil
	}
	if size > convMaxDirTable {
		return nil, convErr(ConvErrCorruptSource, "directory table size %d exceeds limit", size)
	}
	if err := convCheckExtent(part.Size(), sector, size, "directory table"); err != nil {
		return nil, err
	}
	sectors := (int64(size) + convSectorSize - 1) / convSectorSize
	var entries []convDirEntry
	buf := make([]byte, convSectorSize)
	for s := int64(0); s < sectors; s++ {
		off := (int64(sector) + s) * convSectorSize
		want := min(int64(convSectorSize), part.Size()-off)
		read, err := part.ReadAt(buf[:want], off)
		if int64(read) < want {
			if err != nil && !errors.Is(err, io.EOF) {
				return nil, convWrap(ConvErrIO, err, "read directory table")
			}
			return nil, convErr(ConvErrIncompleteSource, "directory table is truncated")
		}
		sectorData := buf[:want]
		pos := 0
		for pos+14 <= len(sectorData) {
			rest := sectorData[pos:]
			if convAllByte(rest, 0xff) || convAllByte(rest, 0x00) {
				break
			}
			nameLen := int(sectorData[pos+13])
			if nameLen == 0 {
				return nil, convErr(ConvErrCorruptSource, "directory entry with empty name at sector %d offset %d", sector, pos)
			}
			if pos+14+nameLen > len(sectorData) {
				return nil, convErr(ConvErrCorruptSource, "directory entry name overruns its sector")
			}
			// The entry must start inside the declared table size.
			if s*convSectorSize+int64(pos) >= int64(size) {
				return nil, convErr(ConvErrCorruptSource, "directory entry starts past the declared table size")
			}
			name := string(sectorData[pos+14 : pos+14+nameLen])
			if err := convValidateName(name); err != nil {
				return nil, err
			}
			entries = append(entries, convDirEntry{
				sector: le.Uint32(sectorData[pos+4:]),
				size:   le.Uint32(sectorData[pos+8:]),
				attrs:  sectorData[pos+12],
				name:   name,
			})
			pos = (pos + 14 + nameLen + 3) &^ 3
		}
		if pos < len(sectorData) {
			rest := sectorData[pos:]
			if !convAllByte(rest, 0xff) && !convAllByte(rest, 0x00) {
				return nil, convErr(ConvErrCorruptSource, "directory table has a truncated trailing entry")
			}
		}
	}
	return entries, nil
}

func convAllByte(b []byte, v byte) bool {
	for _, c := range b {
		if c != v {
			return false
		}
	}
	return true
}

type convWalkState struct {
	entries int
	used    int64
	files   int
	seenDir map[[2]uint32]bool
}

// convBuildTree recursively parses and validates the whole partition tree,
// computing the last used byte. It reads only directory tables.
func convBuildTree(part convPartition, rootSector, rootSize uint32) (*convXNode, int64, int, error) {
	st := &convWalkState{
		used:    (convVolDescSec + 1) * convSectorSize,
		seenDir: map[[2]uint32]bool{},
	}
	root := &convXNode{Name: "", Dir: true, Sector: rootSector, Size: rootSize}
	if err := convWalkDir(part, root, 0, st); err != nil {
		return nil, 0, 0, err
	}
	used := (st.used + convSectorSize - 1) / convSectorSize * convSectorSize
	if used > part.Size() {
		used = part.Size()
	}
	return root, used, st.files, nil
}

func convWalkDir(part convPartition, dir *convXNode, depth int, st *convWalkState) error {
	if depth > convMaxDepth {
		return convErr(ConvErrCorruptSource, "directory nesting exceeds %d levels", convMaxDepth)
	}
	key := [2]uint32{dir.Sector, dir.Size}
	if dir.Size > 0 {
		if st.seenDir[key] {
			return convErr(ConvErrCorruptSource, "directory table at sector %d is referenced twice (cycle or alias)", dir.Sector)
		}
		st.seenDir[key] = true
		st.used = max(st.used, int64(dir.Sector)*convSectorSize+int64(dir.Size))
	}
	entries, err := convReadDirTable(part, dir.Sector, dir.Size)
	if err != nil {
		return err
	}
	seenNames := map[string]bool{}
	for _, e := range entries {
		st.entries++
		if st.entries > convMaxEntries {
			return convErr(ConvErrCorruptSource, "partition has more than %d entries", convMaxEntries)
		}
		lower := strings.ToLower(e.name)
		if seenNames[lower] {
			return convErr(ConvErrCorruptSource, "duplicate name %q in one directory", e.name)
		}
		seenNames[lower] = true
		node := &convXNode{Name: e.name, Dir: e.attrs&convAttrDir != 0, Sector: e.sector, Size: e.size}
		if err := convCheckExtent(part.Size(), e.sector, e.size, "entry "+e.name); err != nil {
			return err
		}
		if e.size > 0 {
			st.used = max(st.used, int64(e.sector)*convSectorSize+int64(e.size))
		}
		if node.Dir {
			if err := convWalkDir(part, node, depth+1, st); err != nil {
				return err
			}
		} else {
			st.files++
		}
		dir.Children = append(dir.Children, node)
	}
	return nil
}

func convFindExecEntry(root *convXNode) *convXNode {
	var xbe *convXNode
	for _, c := range root.Children {
		if c.Dir {
			continue
		}
		switch strings.ToLower(c.Name) {
		case "default.xex":
			return c
		case "default.xbe":
			xbe = c
		}
	}
	return xbe
}

// convParseDisc parses a partition fully: descriptor, tree, executable.
func convParseDisc(part convPartition, format string, offset, fileSize int64) (*convDisc, error) {
	rootSector, rootSize, err := convVolDesc(part)
	if err != nil {
		return nil, err
	}
	root, used, files, err := convBuildTree(part, rootSector, rootSize)
	if err != nil {
		return nil, err
	}
	execEntry := convFindExecEntry(root)
	if execEntry == nil {
		return nil, convErr(ConvErrUnsupportedSource,
			"no default.xex/default.xbe in the partition root")
	}
	exec, err := convReadExec(part, execEntry)
	if err != nil {
		return nil, err
	}
	return &convDisc{
		part: part, partitionFormat: format, partitionOffset: offset,
		fileSize: fileSize, root: root, exec: exec, usedBytes: used,
		fileCount: files,
	}, nil
}

// convOpenDiscImage detects the game partition in an opened disc image.
// The caller keeps ownership of f.
func convOpenDiscImage(f *os.File) (*convDisc, error) {
	st, err := f.Stat()
	if err != nil {
		return nil, convWrap(ConvErrIO, err, "stat disc image")
	}
	if !st.Mode().IsRegular() {
		return nil, convErr(ConvErrUnsupportedSource, "disc image is not a regular file")
	}
	var magicSeen bool
	var lastErr error
	for _, cand := range convPartitionOffsets {
		if cand.offset+(convVolDescSec+1)*convSectorSize > st.Size() {
			continue
		}
		part := &convFilePartition{f: f, off: cand.offset, size: st.Size() - cand.offset}
		rootSector, rootSize, err := convVolDesc(part)
		if err != nil {
			continue
		}
		magicSeen = true
		// The game partition root contains the executable; the video
		// partition does not. Check the root table before committing.
		entries, err := convReadDirTable(part, rootSector, rootSize)
		if err != nil {
			lastErr = err
			continue
		}
		hasExec := false
		for _, e := range entries {
			if e.attrs&convAttrDir == 0 &&
				(strings.EqualFold(e.name, "default.xex") || strings.EqualFold(e.name, "default.xbe")) {
				hasExec = true
				break
			}
		}
		if !hasExec {
			continue
		}
		return convParseDisc(part, cand.name, cand.offset, st.Size())
	}
	if magicSeen {
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, convErr(ConvErrUnsupportedSource,
			"XDVDFS partition found but no default.xex/default.xbe in its root")
	}
	return nil, convErr(ConvErrUnsupportedSource,
		"no XDVDFS game partition found; not an Xbox/Xbox 360 disc image")
}

func convOpenISOSource(src ConversionSource) (*os.File, *convDisc, error) {
	if src.Open == nil {
		return nil, nil, convErr(ConvErrUnsupportedSource, "iso source has no Open callback")
	}
	f, err := src.Open()
	if err != nil {
		return nil, nil, convWrap(ConvErrIO, err, "open disc image")
	}
	disc, err := convOpenDiscImage(f)
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, disc, nil
}

func convProbeISO(src ConversionSource) (ConversionProbe, error) {
	f, disc, err := convOpenISOSource(src)
	if err != nil {
		return ConversionProbe{}, err
	}
	defer f.Close()
	format := FormatISOOriginal
	if disc.partitionOffset == 0 {
		format = FormatXISOTrimmed
	}
	return ConversionProbe{
		Kind: "iso", Format: format,
		TitleID: disc.exec.titleHex(), MediaID: disc.exec.mediaHex(),
		Disc: int(disc.exec.Disc), Discs: int(disc.exec.Discs),
		Name: src.Name, SizeBytes: disc.fileSize, FileCount: disc.fileCount,
		PartitionFormat: disc.partitionFormat,
		PartitionOffset: disc.partitionOffset, UsedBytes: disc.usedBytes,
	}, nil
}

// convExtractTree extracts a parsed partition tree under destRoot (which
// must not exist yet or be an empty directory). Returns file count, total
// file bytes and manifest lines for hashing.
func convExtractTree(ctx context.Context, disc *convDisc, destRoot string, prog *convProgress) (int, int64, []string, error) {
	if err := os.MkdirAll(destRoot, 0755); err != nil {
		return 0, 0, nil, convWrap(ConvErrIO, err, "create extraction directory")
	}
	var manifest []string
	var total int64
	files := 0
	var walk func(node *convXNode, rel string) error
	walk = func(node *convXNode, rel string) error {
		children := slices.Clone(node.Children)
		slices.SortFunc(children, func(a, b *convXNode) int {
			return strings.Compare(strings.ToUpper(a.Name), strings.ToUpper(b.Name))
		})
		for _, child := range children {
			if err := convCtxErr(ctx); err != nil {
				return err
			}
			childRel := child.Name
			if rel != "" {
				childRel = rel + "/" + child.Name
			}
			dest := filepath.Join(destRoot, filepath.FromSlash(childRel))
			if child.Dir {
				if err := os.Mkdir(dest, 0755); err != nil {
					return convWrap(ConvErrIO, err, "create directory %s", childRel)
				}
				if err := walk(child, childRel); err != nil {
					return err
				}
				continue
			}
			out, err := convCreateFile(dest)
			if err != nil {
				return err
			}
			h := sha256.New()
			err = convCopyRange(ctx, disc.part, int64(child.Sector)*convSectorSize,
				int64(child.Size), out, h, prog)
			closeErr := out.Close()
			if err != nil {
				return err
			}
			if closeErr != nil {
				return convWrap(ConvErrIO, closeErr, "close %s", childRel)
			}
			files++
			total += int64(child.Size)
			manifest = append(manifest, fmt.Sprintf("%s\t%d\t%s", childRel, child.Size, convSHA256Hex(h)))
		}
		return nil
	}
	if err := walk(disc.root, ""); err != nil {
		return 0, 0, nil, err
	}
	return files, total, manifest, nil
}

func convFromISO(ctx context.Context, src ConversionSource, route ConversionRoute, dest string, prog *convProgress) (ConversionResult, error) {
	f, disc, err := convOpenISOSource(src)
	if err != nil {
		return ConversionResult{}, err
	}
	defer f.Close()
	switch route {
	case RouteISOToGOD:
		prog.total = disc.usedBytes
		result, err := convWriteGOD(ctx, disc.part, disc.usedBytes, disc.exec, src.Name, dest, prog)
		if err != nil {
			return ConversionResult{}, err
		}
		result.Route = route
		result.Notes = append(result.Notes,
			"Game partition trimmed to the last used sector; data outside XDVDFS file extents is not stored.")
		if err := convVerifyOutput(dest, result); err != nil {
			return ConversionResult{}, err
		}
		return result, nil
	case RouteISOToXEX:
		prog.total = convTreeFileBytes(disc.root)
		return convExtractToResult(ctx, disc, route, dest, prog)
	case RouteISOToXISO:
		prog.total = disc.usedBytes
		name := convOutputBase(disc.exec) + ".xiso.iso"
		out, err := convCreateFile(filepath.Join(dest, name))
		if err != nil {
			return ConversionResult{}, err
		}
		h := sha256.New()
		err = convCopyRange(ctx, disc.part, 0, disc.usedBytes, out, h, prog)
		closeErr := out.Close()
		if err != nil {
			return ConversionResult{}, err
		}
		if closeErr != nil {
			return ConversionResult{}, convWrap(ConvErrIO, closeErr, "close XISO output")
		}
		result := convResult(route, FormatXISOTrimmed, disc.exec)
		result.OutputPath = name
		result.Paths = []string{name}
		result.SizeBytes = disc.usedBytes
		result.SHA256 = convSHA256Hex(h)
		result.SHA256Kind = "file"
		result.FileCount = 1
		result.Notes = []string{
			"Game partition only, trimmed to the last used sector; video/security partitions and data outside XDVDFS file extents are dropped.",
		}
		if err := convVerifyOutput(dest, result); err != nil {
			return ConversionResult{}, err
		}
		return result, nil
	}
	return ConversionResult{}, convErr(ConvErrUnsupportedRoute, "route %s is not an ISO route", route)
}

func convTreeFileBytes(node *convXNode) int64 {
	var total int64
	for _, c := range node.Children {
		if c.Dir {
			total += convTreeFileBytes(c)
		} else {
			total += int64(c.Size)
		}
	}
	return total
}

// convExtractToResult is shared by iso-to-xex and god-to-xex.
func convExtractToResult(ctx context.Context, disc *convDisc, route ConversionRoute, dest string, prog *convProgress) (ConversionResult, error) {
	base := convOutputBase(disc.exec)
	files, total, manifest, err := convExtractTree(ctx, disc, filepath.Join(dest, base), prog)
	if err != nil {
		return ConversionResult{}, err
	}
	result := convResult(route, FormatXEXExtracted, disc.exec)
	result.OutputPath = base
	result.Paths = []string{base}
	result.SizeBytes = total
	result.SHA256 = convManifestHash(manifest)
	result.SHA256Kind = "manifest"
	result.FileCount = files
	if err := convVerifyOutput(dest, result); err != nil {
		return ConversionResult{}, err
	}
	return result, nil
}

func convVerifyImagePath(path string, format ConversionFormat) (ConversionVerification, error) {
	f, err := os.Open(path)
	if err != nil {
		return ConversionVerification{}, convWrap(ConvErrIO, err, "open image")
	}
	defer f.Close()
	v := ConversionVerification{Format: format, FileCount: 1}
	disc, err := convOpenDiscImage(f)
	if err != nil {
		v.Issues = append(v.Issues, err.Error())
		return v, nil
	}
	v.TitleID, v.MediaID = disc.exec.titleHex(), disc.exec.mediaHex()
	v.Disc, v.Discs = int(disc.exec.Disc), int(disc.exec.Discs)
	v.SizeBytes = disc.fileSize
	switch format {
	case FormatXISOTrimmed:
		if disc.partitionOffset != 0 {
			v.Issues = append(v.Issues, fmt.Sprintf("game partition is at offset 0x%X, not 0", disc.partitionOffset))
		}
		if disc.fileSize > disc.usedBytes {
			v.Issues = append(v.Issues, fmt.Sprintf("image has %d trailing bytes past the last used sector", disc.fileSize-disc.usedBytes))
		}
	case FormatISOReconstructed:
		if disc.partitionOffset != convXGD3Offset {
			v.Issues = append(v.Issues, fmt.Sprintf("game partition is at offset 0x%X, not the XGD3 offset 0x%X", disc.partitionOffset, convXGD3Offset))
		}
	}
	v.Valid = len(v.Issues) == 0
	return v, nil
}

// --- extracted folder (XEX) source and XDVDFS image building ---

// convFSNode is one entry of an extracted folder. sector/storedSize/table
// are filled in by the image builder's allocation pass.
type convFSNode struct {
	Name     string
	Path     string // absolute source path (root only for the root node)
	Dir      bool
	Size     int64
	Children []*convFSNode

	sector     uint32
	storedSize uint32
	table      []*convBuildEntry
}

type convBuildEntry struct {
	node        *convFSNode
	left, right *convBuildEntry
	offset      int
}

// convScanXEXDir validates and inventories an extracted folder.
func convScanXEXDir(root string) (*convFSNode, convExecInfo, int, int64, error) {
	if root == "" || !filepath.IsAbs(root) {
		return nil, convExecInfo{}, 0, 0, convErr(ConvErrUnsupportedSource,
			"xex source root must be an absolute path")
	}
	st, err := os.Lstat(root)
	if err != nil {
		return nil, convExecInfo{}, 0, 0, convWrap(ConvErrIO, err, "stat extracted folder")
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return nil, convExecInfo{}, 0, 0, convErr(ConvErrUnsupportedSource,
			"xex source root is not a plain directory")
	}
	state := &struct {
		entries int
		files   int
		bytes   int64
	}{}
	var scan func(dir string, depth int) (*convFSNode, error)
	scan = func(dir string, depth int) (*convFSNode, error) {
		if depth > convMaxDepth {
			return nil, convErr(ConvErrCorruptSource, "folder nesting exceeds %d levels", convMaxDepth)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, convWrap(ConvErrIO, err, "read extracted folder")
		}
		node := &convFSNode{Dir: true, Path: dir}
		seen := map[string]bool{}
		for _, e := range entries {
			state.entries++
			if state.entries > convMaxEntries {
				return nil, convErr(ConvErrCorruptSource, "folder has more than %d entries", convMaxEntries)
			}
			name := e.Name()
			if err := convValidateName(name); err != nil {
				return nil, err
			}
			lower := strings.ToLower(name)
			if seen[lower] {
				return nil, convErr(ConvErrCorruptSource, "duplicate name %q in one directory", name)
			}
			seen[lower] = true
			childPath := filepath.Join(dir, name)
			info, err := os.Lstat(childPath)
			if err != nil {
				return nil, convWrap(ConvErrIO, err, "stat %s", name)
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return nil, convErr(ConvErrCorruptSource, "%s is a symbolic link", name)
			}
			switch {
			case info.IsDir():
				child, err := scan(childPath, depth+1)
				if err != nil {
					return nil, err
				}
				child.Name = name
				node.Children = append(node.Children, child)
			case info.Mode().IsRegular():
				if info.Size() > 0xffffffff {
					return nil, convErr(ConvErrUnsupportedSource, "%s exceeds the 4 GiB XDVDFS file limit", name)
				}
				state.files++
				state.bytes += info.Size()
				node.Children = append(node.Children, &convFSNode{
					Name: name, Path: childPath, Size: info.Size(),
				})
			default:
				return nil, convErr(ConvErrCorruptSource, "%s is not a regular file or directory", name)
			}
		}
		return node, nil
	}
	rootNode, err := scan(root, 0)
	if err != nil {
		return nil, convExecInfo{}, 0, 0, err
	}
	var execNode *convFSNode
	for _, c := range rootNode.Children {
		if c.Dir {
			continue
		}
		if strings.EqualFold(c.Name, "default.xex") {
			execNode = c
			break
		}
		if strings.EqualFold(c.Name, "default.xbe") && execNode == nil {
			execNode = c
		}
	}
	if execNode == nil {
		return nil, convExecInfo{}, 0, 0, convErr(ConvErrUnsupportedSource,
			"no default.xex/default.xbe in the extracted folder root")
	}
	exec, err := convReadExecFile(execNode)
	if err != nil {
		return nil, convExecInfo{}, 0, 0, err
	}
	return rootNode, exec, state.files, state.bytes, nil
}

func convReadExecFile(node *convFSNode) (convExecInfo, error) {
	f, err := os.Open(node.Path)
	if err != nil {
		return convExecInfo{}, convWrap(ConvErrIO, err, "open %s", node.Name)
	}
	defer f.Close()
	n := min(node.Size, convExecReadMax)
	if n < 24 {
		return convExecInfo{}, convErr(ConvErrCorruptSource, "%s is too small (%d bytes)", node.Name, node.Size)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(f, buf); err != nil {
		return convExecInfo{}, convErr(ConvErrIncompleteSource, "%s is truncated", node.Name)
	}
	return convParseExec(buf)
}

func convProbeXEX(src ConversionSource) (ConversionProbe, error) {
	_, exec, files, total, err := convScanXEXDir(src.RootDir)
	if err != nil {
		return ConversionProbe{}, err
	}
	return ConversionProbe{
		Kind: "xex", Format: FormatXEXExtracted,
		TitleID: exec.titleHex(), MediaID: exec.mediaHex(),
		Disc: int(exec.Disc), Discs: int(exec.Discs),
		Name: src.Name, SizeBytes: total, FileCount: files,
	}, nil
}

func convVerifyXEXPath(path string) (ConversionVerification, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return ConversionVerification{}, convWrap(ConvErrIO, err, "resolve extracted folder")
	}
	v := ConversionVerification{Format: FormatXEXExtracted}
	_, exec, files, total, err := convScanXEXDir(abs)
	if err != nil {
		v.Issues = append(v.Issues, err.Error())
		return v, nil
	}
	v.Valid = true
	v.TitleID, v.MediaID = exec.titleHex(), exec.mediaHex()
	v.Disc, v.Discs = int(exec.Disc), int(exec.Discs)
	v.SizeBytes, v.FileCount = total, files
	return v, nil
}

// convSortedChildren returns children in XDVDFS name order
// (case-insensitive), the order the directory AVL tree is keyed by.
func convSortedChildren(node *convFSNode) []*convFSNode {
	children := slices.Clone(node.Children)
	slices.SortFunc(children, func(a, b *convFSNode) int {
		if c := strings.Compare(strings.ToUpper(a.Name), strings.ToUpper(b.Name)); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return children
}

// convBuildTableLayout builds the balanced directory tree for one folder
// and assigns each entry its byte offset in the table. Entries are laid
// out in tree preorder so the root entry sits at offset 0, packed into
// sectors with 0xFF padding where an entry would straddle a sector.
// Returns the table size in bytes (a whole number of sectors).
func convBuildTableLayout(node *convFSNode) int {
	children := convSortedChildren(node)
	if len(children) == 0 {
		node.table = nil
		return 0
	}
	var build func(list []*convFSNode) *convBuildEntry
	build = func(list []*convFSNode) *convBuildEntry {
		if len(list) == 0 {
			return nil
		}
		mid := len(list) / 2
		e := &convBuildEntry{node: list[mid]}
		e.left = build(list[:mid])
		e.right = build(list[mid+1:])
		return e
	}
	rootEntry := build(children)
	var order []*convBuildEntry
	var preorder func(e *convBuildEntry)
	preorder = func(e *convBuildEntry) {
		if e == nil {
			return
		}
		order = append(order, e)
		preorder(e.left)
		preorder(e.right)
	}
	preorder(rootEntry)
	pos := 0
	for _, e := range order {
		entryLen := (14 + len(e.node.Name) + 3) &^ 3
		if pos%convSectorSize+entryLen > convSectorSize {
			pos = (pos/convSectorSize + 1) * convSectorSize
		}
		e.offset = pos
		pos += entryLen
	}
	node.table = order
	return (pos + convSectorSize - 1) / convSectorSize * convSectorSize
}

// convAllocate assigns sectors depth-first: a directory table first, then
// its children in name order. Returns the next free sector.
func convAllocate(node *convFSNode, next uint32) (uint32, error) {
	tableBytes := convBuildTableLayout(node)
	node.sector = next
	node.storedSize = uint32(tableBytes)
	next += uint32(tableBytes / convSectorSize)
	for _, child := range convSortedChildren(node) {
		if child.Dir {
			var err error
			next, err = convAllocate(child, next)
			if err != nil {
				return 0, err
			}
			continue
		}
		child.sector = next
		child.storedSize = uint32(child.Size)
		if child.Size > 0 {
			next += uint32((child.Size + convSectorSize - 1) / convSectorSize)
		}
		if next > 0xffffff {
			return 0, convErr(ConvErrUnsupportedSource, "extracted folder is too large for XDVDFS")
		}
	}
	return next, nil
}

// convBuildXISO writes an XDVDFS image of the scanned folder to outPath.
// The volume descriptor is at sector 0x20; everything before it is zero.
// Timestamps are zero so output is deterministic for identical input.
func convBuildXISO(ctx context.Context, root *convFSNode, outPath string, prog *convProgress, wantHash bool) (int64, string, error) {
	next, err := convAllocate(root, convVolDescSec+1)
	if err != nil {
		return 0, "", err
	}
	totalSize := int64(next) * convSectorSize
	out, err := convCreateFile(outPath)
	if err != nil {
		return 0, "", err
	}
	defer out.Close()
	if err := out.Truncate(totalSize); err != nil {
		return 0, "", convWrap(ConvErrIO, err, "size XISO output")
	}
	// Volume descriptor: magic, root table location, zero timestamp, and
	// the magic repeated in the last 20 bytes of the sector.
	desc := make([]byte, convSectorSize)
	copy(desc, convXDVDFSMagic)
	le.PutUint32(desc[20:], root.sector)
	le.PutUint32(desc[24:], root.storedSize)
	copy(desc[convSectorSize-20:], convXDVDFSMagic)
	if _, err := out.WriteAt(desc, convVolDescSec*convSectorSize); err != nil {
		return 0, "", convWrap(ConvErrIO, err, "write volume descriptor")
	}
	if err := convWriteFSNode(ctx, out, root, prog); err != nil {
		return 0, "", err
	}
	if err := out.Close(); err != nil {
		return 0, "", convWrap(ConvErrIO, err, "close XISO output")
	}
	if !wantHash {
		return totalSize, "", nil
	}
	// Hash the finished image by streaming it back; a single-file output
	// hash must cover padding and tables too.
	hash, err := convHashFile(ctx, outPath)
	if err != nil {
		return 0, "", err
	}
	return totalSize, hash, nil
}

func convWriteFSNode(ctx context.Context, out *os.File, node *convFSNode, prog *convProgress) error {
	if err := convCtxErr(ctx); err != nil {
		return err
	}
	if node.storedSize > 0 {
		// Write the table sector by sector (0xFF padding).
		sectors := int(node.storedSize) / convSectorSize
		for s := 0; s < sectors; s++ {
			buf := make([]byte, convSectorSize)
			for i := range buf {
				buf[i] = 0xff
			}
			for _, e := range node.table {
				if e.offset/convSectorSize != s {
					continue
				}
				pos := e.offset % convSectorSize
				if e.left != nil {
					le.PutUint16(buf[pos:], uint16(e.left.offset/4))
				} else {
					le.PutUint16(buf[pos:], 0)
				}
				if e.right != nil {
					le.PutUint16(buf[pos+2:], uint16(e.right.offset/4))
				} else {
					le.PutUint16(buf[pos+2:], 0)
				}
				le.PutUint32(buf[pos+4:], e.node.sector)
				le.PutUint32(buf[pos+8:], e.node.storedSize)
				buf[pos+12] = 0
				if e.node.Dir {
					buf[pos+12] = convAttrDir
				}
				buf[pos+13] = byte(len(e.node.Name))
				copy(buf[pos+14:], e.node.Name)
			}
			if _, err := out.WriteAt(buf, int64(node.sector+uint32(s))*convSectorSize); err != nil {
				return convWrap(ConvErrIO, err, "write directory table")
			}
		}
	}
	for _, child := range convSortedChildren(node) {
		if child.Dir {
			if err := convWriteFSNode(ctx, out, child, prog); err != nil {
				return err
			}
			continue
		}
		if child.Size == 0 {
			continue
		}
		if err := convCopyFSFile(ctx, child, out, int64(child.sector)*convSectorSize, prog); err != nil {
			return err
		}
	}
	return nil
}

// convCopyFSFile streams one extracted file into the image, verifying it
// did not change size while being read.
func convCopyFSFile(ctx context.Context, node *convFSNode, out *os.File, outOff int64, prog *convProgress) error {
	in, err := os.Open(node.Path)
	if err != nil {
		return convWrap(ConvErrIO, err, "open %s", node.Name)
	}
	defer in.Close()
	if st, err := in.Stat(); err != nil || !st.Mode().IsRegular() || st.Size() != node.Size {
		return convErr(ConvErrCorruptSource, "%s changed while converting", node.Name)
	}
	buf := make([]byte, convCopyBufSize)
	var done int64
	for done < node.Size {
		if err := convCtxErr(ctx); err != nil {
			return err
		}
		want := min(int64(len(buf)), node.Size-done)
		read, err := in.ReadAt(buf[:want], done)
		if int64(read) < want {
			if err != nil && !errors.Is(err, io.EOF) {
				return convWrap(ConvErrIO, err, "read %s", node.Name)
			}
			return convErr(ConvErrIncompleteSource, "%s is truncated", node.Name)
		}
		if _, err := out.WriteAt(buf[:want], outOff+done); err != nil {
			return convWrap(ConvErrIO, err, "write %s into image", node.Name)
		}
		done += want
		prog.add(want)
	}
	var extra [1]byte
	if read, _ := in.ReadAt(extra[:], node.Size); read > 0 {
		return convErr(ConvErrCorruptSource, "%s changed while converting", node.Name)
	}
	return nil
}

func convHashFile(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", convWrap(ConvErrIO, err, "open output for hashing")
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, convCopyBufSize)
	for {
		if err := convCtxErr(ctx); err != nil {
			return "", err
		}
		n, err := f.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", convWrap(ConvErrIO, err, "hash output")
		}
	}
	return convSHA256Hex(h), nil
}

func convFromXEX(ctx context.Context, src ConversionSource, route ConversionRoute, dest string, prog *convProgress) (ConversionResult, error) {
	root, exec, files, totalBytes, err := convScanXEXDir(src.RootDir)
	if err != nil {
		return ConversionResult{}, err
	}
	base := convOutputBase(exec)
	switch route {
	case RouteXEXToXISO:
		prog.total = totalBytes
		name := base + ".xiso.iso"
		size, hash, err := convBuildXISO(ctx, root, filepath.Join(dest, name), prog, true)
		if err != nil {
			return ConversionResult{}, err
		}
		result := convResult(route, FormatXISOTrimmed, exec)
		result.OutputPath = name
		result.Paths = []string{name}
		result.SizeBytes = size
		result.SHA256 = hash
		result.SHA256Kind = "file"
		result.FileCount = 1
		result.Notes = []string{fmt.Sprintf("Built XDVDFS image from %d extracted files.", files)}
		if err := convVerifyOutput(dest, result); err != nil {
			return ConversionResult{}, err
		}
		return result, nil
	case RouteXEXToGOD:
		// Via an intermediate XISO inside dest, removed afterwards. The
		// GOD writer consumes the image's game partition (the whole file).
		prog.total = totalBytes * 2
		intermediate := filepath.Join(dest, ".intermediate-"+base+".xiso.iso")
		if _, _, err := convBuildXISO(ctx, root, intermediate, prog, false); err != nil {
			return ConversionResult{}, err
		}
		f, err := os.Open(intermediate)
		if err != nil {
			return ConversionResult{}, convWrap(ConvErrIO, err, "open intermediate XISO")
		}
		disc, err := convOpenDiscImage(f)
		if err != nil {
			f.Close()
			return ConversionResult{}, err
		}
		prog.total = prog.done + disc.usedBytes
		result, err := convWriteGOD(ctx, disc.part, disc.usedBytes, disc.exec, src.Name, dest, prog)
		f.Close()
		if err != nil {
			return ConversionResult{}, err
		}
		if err := os.Remove(intermediate); err != nil {
			return ConversionResult{}, convWrap(ConvErrIO, err, "remove intermediate XISO")
		}
		result.Route = route
		result.Notes = append(result.Notes,
			"Built via an intermediate XISO image; the GOD package stores that partition trimmed to the last used sector.")
		if err := convVerifyOutput(dest, result); err != nil {
			return ConversionResult{}, err
		}
		return result, nil
	}
	return ConversionResult{}, convErr(ConvErrUnsupportedRoute, "route %s is not an XEX route", route)
}
