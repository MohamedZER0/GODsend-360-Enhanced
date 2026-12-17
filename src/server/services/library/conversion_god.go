package library

// GOD (Games on Demand / SVOD) package writing and reading.
//
// A GOD package is a 45056-byte LIVE header file plus a sibling
// "<header>.data" directory of DataNNNN segment files. The stored payload
// is the disc's game partition, split into 4096-byte blocks:
//
//	segment = [MHT][subpart 0][subpart 1]...[subpart 202]
//	subpart = [SHT][204 data blocks]
//	MHT/SHT = 4096-byte hash list of up to 204 SHA-1 hashes
//
// Each SHT entry is the SHA-1 of one data block (the final block of the
// final segment may be short and is hashed as stored). Each MHT entry is
// the SHA-1 of one whole SHT block; a non-final segment's MHT has one
// extra entry holding the SHA-1 of the next segment's MHT, chaining the
// segments right-to-left. The header stores the SHA-1 of the first
// segment's final MHT as the root hash. A full segment holds
// 203*204 = 41412 data blocks.
//
// The header is constructed programmatically (buildConvGODHeader) rather
// than copied from the legacy converter's embedded empty_live.bin template
// (vendored from iliazeus/iso2god-rs, MIT). Only documented field values
// are written; the signature area stays zero, so packages are unsigned in
// exactly the same sense as legacy/iso2god-rs output (their template
// signature does not cover the modified header either) and are meant for
// Aurora/RGH-style use, not retail authentication. No signature,
// licensing or DRM data is created or altered.

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf16"
)

const (
	convGODBlockSize      = 4096
	convGODBlocksPerSub   = 204
	convGODSubsPerPart    = 203
	convGODBlocksPerPart  = convGODBlocksPerSub * convGODSubsPerPart // 41412
	convGODSubDataSize    = convGODBlocksPerSub * convGODBlockSize   // 835584
	convGODFullPartSize   = (1 + convGODSubsPerPart + convGODBlocksPerPart) * convGODBlockSize
	convGODHeaderSize     = 45056 // 0xB000
	convGODHeaderDeclared = 0xad0e
	convContentGOD        = 0x00007000
	convContentOriginal   = 0x00005000
)

var convSegmentName = regexp.MustCompile(`^Data[0-9]{4}$`)

// convHashList is a 4096-byte block of up to 204 SHA-1 hashes.
type convHashList struct {
	buf [convGODBlockSize]byte
	n   int
}

func (h *convHashList) addBlock(block []byte) {
	d := sha1.Sum(block)
	copy(h.buf[h.n*20:], d[:])
	h.n++
}

func (h *convHashList) addHash(hash [20]byte) {
	copy(h.buf[h.n*20:], hash[:])
	h.n++
}

func (h *convHashList) digest() [20]byte { return sha1.Sum(h.buf[:]) }

func (h *convHashList) entry(i int) []byte { return h.buf[i*20 : (i+1)*20] }

// convGODLayout returns the deterministic relative paths of a GOD package.
func convGODLayout(exec convExecInfo) (headerRel, dataDirRel, contentType string) {
	contentType = "00007000"
	mediaName := exec.mediaHex()
	if exec.Original {
		contentType = "00005000"
		mediaName = exec.titleHex()
	}
	headerRel = exec.titleHex() + "/" + contentType + "/" + mediaName
	dataDirRel = headerRel + ".data"
	return headerRel, dataDirRel, contentType
}

// buildConvGODHeader constructs the 45056-byte LIVE/SVOD header.
//
// Fields written (all big-endian unless noted):
//
//	0x0000  "LIVE" magic
//	0x032C  content ID: SHA-1 of header bytes [0x344:0xB000]
//	0x0340  declared header size (0xAD0E, the value iso2god-rs writes)
//	0x0344  content type (0x7000 GOD, 0x5000 Original Xbox)
//	0x0348  metadata version (2)
//	0x034C  content size: total segment bytes (uint64)
//	0x0354  execution info: media ID, version, base version, title ID,
//	        platform, executable type, disc number, disc count
//	0x0379  SVOD volume descriptor: length 0x24, descriptor bytes
//	        0x05 0x05 0x11 as written by iso2god-rs, root hash at 0x37D,
//	        allocated blocks (24-bit) at 0x392, unallocated blocks
//	        (16-bit, 0) at 0x395
//	0x039D  data file (segment) count
//	0x03A1  combined segment size in bytes (uint64)
//	0x03A9  descriptor type 1 (SVOD)
//	0x0411  display title, UTF-16BE, fits the first 256-byte name slot
//	0x1691  display title again, truncated to that slot
//
// Everything else is zero, including the signature area and thumbnail
// sizes (no thumbnail). The catalog scanner's packageMetadata accepts
// this layout: declared size within the file, descriptor length 0x24,
// SVOD type 1, and the declared segment count/bytes match the segments
// exactly (the legacy writer's shifted fields only matched by accident
// for small counts and 256-byte-multiple sizes).
func buildConvGODHeader(exec convExecInfo, displayName string, blockCount uint64, segmentSizes []int64, rootHash [20]byte) []byte {
	buf := make([]byte, convGODHeaderSize)
	copy(buf, "LIVE")
	contentType := uint32(convContentGOD)
	if exec.Original {
		contentType = convContentOriginal
	}
	var segmentBytes int64
	for _, s := range segmentSizes {
		segmentBytes += s
	}
	be.PutUint32(buf[0x340:], convGODHeaderDeclared)
	be.PutUint32(buf[0x344:], contentType)
	be.PutUint32(buf[0x348:], 2)
	be.PutUint64(buf[0x34c:], uint64(segmentBytes))
	be.PutUint32(buf[0x354:], exec.MediaID)
	be.PutUint32(buf[0x358:], exec.Version)
	be.PutUint32(buf[0x35c:], exec.BaseVersion)
	be.PutUint32(buf[0x360:], exec.TitleID)
	buf[0x364] = exec.Platform
	buf[0x365] = exec.ExecType
	buf[0x366] = exec.Disc
	buf[0x367] = exec.Discs
	// SVOD volume descriptor.
	buf[0x379] = 0x24
	buf[0x37a], buf[0x37b], buf[0x37c] = 0x05, 0x05, 0x11
	copy(buf[0x37d:], rootHash[:])
	buf[0x392] = byte(blockCount >> 16)
	buf[0x393] = byte(blockCount >> 8)
	buf[0x394] = byte(blockCount)
	be.PutUint32(buf[0x39d:], uint32(len(segmentSizes)))
	be.PutUint64(buf[0x3a1:], uint64(segmentBytes))
	be.PutUint32(buf[0x3a9:], 1)
	if name := strings.TrimSpace(displayName); name != "" {
		convWriteUTF16BE(buf, 0x411, 256, name)
		convWriteUTF16BE(buf, 0x1691, 0x1712-0x1691, name)
	}
	digest := sha1.Sum(buf[0x344:convGODHeaderSize])
	copy(buf[0x32c:], digest[:])
	return buf
}

func convWriteUTF16BE(buf []byte, offset, maxBytes int, s string) {
	units := utf16.Encode([]rune(s))
	maxUnits := (maxBytes - 2) / 2
	if len(units) > maxUnits {
		units = units[:maxUnits]
	}
	for len(units) > 0 && units[len(units)-1] >= 0xd800 && units[len(units)-1] <= 0xdbff {
		units = units[:len(units)-1]
	}
	for i, u := range units {
		be.PutUint16(buf[offset+i*2:], u)
	}
}

// convWriteGOD writes a GOD package for partition[0:dataSize] into dest.
// The caller sets prog.total and the result Route.
func convWriteGOD(ctx context.Context, part convPartition, dataSize int64, exec convExecInfo, displayName, dest string, prog *convProgress) (ConversionResult, error) {
	if dataSize <= 0 || dataSize > part.Size() {
		return ConversionResult{}, convErr(ConvErrCorruptSource, "invalid GOD payload size %d", dataSize)
	}
	blockCount := uint64((dataSize + convGODBlockSize - 1) / convGODBlockSize)
	partCount := int((blockCount + convGODBlocksPerPart - 1) / convGODBlocksPerPart)
	if partCount > 9999 {
		return ConversionResult{}, convErr(ConvErrUnsupportedSource, "payload needs %d GOD segments, more than Data9999", partCount)
	}
	headerRel, dataDirRel, _ := convGODLayout(exec)
	dataDir := filepath.Join(dest, filepath.FromSlash(dataDirRel))
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		return ConversionResult{}, convWrap(ConvErrIO, err, "create GOD data directory")
	}
	mhts := make([]convHashList, partCount)
	segmentSizes := make([]int64, partCount)
	paths := []string{headerRel}
	subBuf := make([]byte, convGODSubDataSize)
	for p := 0; p < partCount; p++ {
		if err := convCtxErr(ctx); err != nil {
			return ConversionResult{}, err
		}
		segName := fmt.Sprintf("Data%04d", p)
		paths = append(paths, dataDirRel+"/"+segName)
		out, err := convCreateFile(filepath.Join(dataDir, segName))
		if err != nil {
			return ConversionResult{}, err
		}
		err = func() error {
			// Placeholder MHT, rewritten after the chain is built.
			if _, err := out.Write(mhts[p].buf[:]); err != nil {
				return convWrap(ConvErrIO, err, "write segment %s", segName)
			}
			partStart := int64(p) * convGODBlocksPerPart * convGODBlockSize
			partEnd := min(partStart+convGODBlocksPerPart*convGODBlockSize, dataSize)
			for pos := partStart; pos < partEnd; {
				if err := convCtxErr(ctx); err != nil {
					return err
				}
				want := min(int64(convGODSubDataSize), partEnd-pos)
				read, err := part.ReadAt(subBuf[:want], pos)
				if int64(read) < want {
					if err != nil && !errors.Is(err, io.EOF) {
						return convWrap(ConvErrIO, err, "read partition at offset %d", pos)
					}
					return convErr(ConvErrIncompleteSource, "partition ended early at offset %d", pos)
				}
				var sht convHashList
				for blk := int64(0); blk < want; blk += convGODBlockSize {
					sht.addBlock(subBuf[blk:min(blk+convGODBlockSize, want)])
				}
				if _, err := out.Write(sht.buf[:]); err != nil {
					return convWrap(ConvErrIO, err, "write segment %s", segName)
				}
				mhts[p].addBlock(sht.buf[:])
				if _, err := out.Write(subBuf[:want]); err != nil {
					return convWrap(ConvErrIO, err, "write segment %s", segName)
				}
				pos += want
				prog.add(want)
			}
			st, err := out.Stat()
			if err != nil {
				return convWrap(ConvErrIO, err, "stat segment %s", segName)
			}
			segmentSizes[p] = st.Size()
			return out.Close()
		}()
		if err != nil {
			out.Close()
			return ConversionResult{}, err
		}
	}
	// MHT chain, right-to-left, then write each segment's final MHT.
	for p := partCount - 2; p >= 0; p-- {
		mhts[p].addHash(mhts[p+1].digest())
	}
	rootHash := mhts[0].digest()
	for p := 0; p < partCount; p++ {
		segPath := filepath.Join(dataDir, fmt.Sprintf("Data%04d", p))
		f, err := os.OpenFile(segPath, os.O_WRONLY, 0)
		if err != nil {
			return ConversionResult{}, convWrap(ConvErrIO, err, "open segment for MHT chain")
		}
		_, werr := f.WriteAt(mhts[p].buf[:], 0)
		cerr := f.Close()
		if werr != nil {
			return ConversionResult{}, convWrap(ConvErrIO, werr, "write MHT chain")
		}
		if cerr != nil {
			return ConversionResult{}, convWrap(ConvErrIO, cerr, "close segment")
		}
	}
	header := buildConvGODHeader(exec, displayName, blockCount, segmentSizes, rootHash)
	headerPath := filepath.Join(dest, filepath.FromSlash(headerRel))
	hf, err := convCreateFile(headerPath)
	if err != nil {
		return ConversionResult{}, err
	}
	if _, err := hf.Write(header); err != nil {
		hf.Close()
		return ConversionResult{}, convWrap(ConvErrIO, err, "write GOD header")
	}
	if err := hf.Close(); err != nil {
		return ConversionResult{}, convWrap(ConvErrIO, err, "close GOD header")
	}
	result := convResult("", FormatGOD, exec)
	result.OutputPath = headerRel
	result.Paths = paths
	result.SizeBytes = int64(len(header))
	for _, s := range segmentSizes {
		result.SizeBytes += s
	}
	result.SHA256 = fmt.Sprintf("%x", sha256.Sum256(header))
	result.SHA256Kind = "god-header"
	result.FileCount = partCount + 1
	result.Notes = []string{
		"GOD header is constructed programmatically and unsigned (like legacy/iso2god-rs output); it is not retail-signed.",
	}
	return result, nil
}

// convGODHeader is the parsed GOD header.
type convGODHeader struct {
	Magic           string
	ContentType     uint32
	Exec            convExecInfo
	RootHash        [20]byte
	BlocksAllocated uint32
	Segments        uint32
	SegmentBytes    uint64
	Name            string
}

func convParseGODHeader(b []byte, fileSize int64) (convGODHeader, error) {
	if fileSize < 0x971a || len(b) < 0x971a {
		return convGODHeader{}, convErr(ConvErrCorruptSource,
			"GOD header is too small (%d bytes)", fileSize)
	}
	magic := string(b[:4])
	if magic != "LIVE" && magic != "PIRS" && magic != "CON " {
		return convGODHeader{}, convErr(ConvErrUnsupportedSource, "GOD header magic %q is not LIVE/PIRS/CON", magic)
	}
	declared := be.Uint32(b[0x340:])
	if declared < 0x971a || int64(declared) > fileSize {
		return convGODHeader{}, convErr(ConvErrCorruptSource,
			"GOD header declares size 0x%X for a %d-byte file", declared, fileSize)
	}
	if b[0x379] != 0x24 {
		return convGODHeader{}, convErr(ConvErrCorruptSource, "GOD volume descriptor length is not 0x24")
	}
	if be.Uint32(b[0x3a9:]) != 1 {
		return convGODHeader{}, convErr(ConvErrUnsupportedSource, "package is not SVOD (descriptor type %d)", be.Uint32(b[0x3a9:]))
	}
	contentType := be.Uint32(b[0x344:])
	if contentType != convContentGOD && contentType != convContentOriginal {
		return convGODHeader{}, convErr(ConvErrUnsupportedSource,
			"content type %08X is not GOD (00007000) or Original Xbox (00005000)", contentType)
	}
	exec := convExecInfo{
		MediaID: be.Uint32(b[0x354:]), Version: be.Uint32(b[0x358:]),
		BaseVersion: be.Uint32(b[0x35c:]), TitleID: be.Uint32(b[0x360:]),
		Platform: b[0x364], ExecType: b[0x365], Disc: b[0x366], Discs: b[0x367],
		Original: contentType == convContentOriginal,
	}
	if exec.TitleID == 0 {
		return convGODHeader{}, convErr(ConvErrCorruptSource, "GOD header has no title ID")
	}
	if exec.Original && exec.MediaID == 0 {
		exec.MediaID = exec.TitleID
	}
	if exec.Discs == 0 {
		exec.Disc, exec.Discs = 1, 1
	} else if exec.Disc == 0 {
		exec.Disc = 1
	}
	if exec.Disc > exec.Discs {
		return convGODHeader{}, convErr(ConvErrCorruptSource,
			"GOD header disc %d of %d is impossible", exec.Disc, exec.Discs)
	}
	h := convGODHeader{
		Magic: magic, ContentType: contentType, Exec: exec,
		BlocksAllocated: uint32(b[0x392])<<16 | uint32(b[0x393])<<8 | uint32(b[0x394]),
		Segments:        be.Uint32(b[0x39d:]),
		SegmentBytes:    be.Uint64(b[0x3a1:]),
		Name:            readText(b[0x411:0x511], be),
	}
	copy(h.RootHash[:], b[0x37d:0x391])
	return h, nil
}

// convGODSource is an opened, structurally validated GOD package.
type convGODSource struct {
	header        convGODHeader
	headerSize    int64
	segNames      []string
	segSizes      []int64
	blockCount    uint64
	partitionSize int64
	openSegment   func(name string) (*os.File, error)
}

// convOpenGODSource validates header and segment structure (not hashes).
func convOpenGODSource(src ConversionSource) (*convGODSource, error) {
	if src.Open == nil {
		return nil, convErr(ConvErrUnsupportedSource, "god source has no Open callback for the header")
	}
	if src.OpenSegment == nil {
		return nil, convErr(ConvErrUnsupportedSource, "god source has no OpenSegment callback")
	}
	hf, err := src.Open()
	if err != nil {
		return nil, convWrap(ConvErrIO, err, "open GOD header")
	}
	defer hf.Close()
	st, err := hf.Stat()
	if err != nil {
		return nil, convWrap(ConvErrIO, err, "stat GOD header")
	}
	if !st.Mode().IsRegular() {
		return nil, convErr(ConvErrUnsupportedSource, "GOD header is not a regular file")
	}
	head := make([]byte, min(st.Size(), 0x971a))
	if _, err := io.ReadFull(hf, head); err != nil {
		return nil, convErr(ConvErrIncompleteSource, "GOD header is truncated")
	}
	header, err := convParseGODHeader(head, st.Size())
	if err != nil {
		return nil, err
	}
	segNames := slices.Clone(src.Segments)
	if len(segNames) == 0 {
		if header.Segments == 0 {
			return nil, convErr(ConvErrIncompleteSource,
				"GOD header declares no segments and none were supplied")
		}
		if header.Segments > 9999 {
			return nil, convErr(ConvErrCorruptSource, "GOD header declares %d segments", header.Segments)
		}
		for i := uint32(0); i < header.Segments; i++ {
			segNames = append(segNames, fmt.Sprintf("Data%04d", i))
		}
	}
	for i, name := range segNames {
		if !convSegmentName.MatchString(name) || name != fmt.Sprintf("Data%04d", i) {
			return nil, convErr(ConvErrCorruptSource,
				"GOD segment %d is named %q, expected Data%04d", i, name, i)
		}
	}
	if header.Segments != 0 && int(header.Segments) != len(segNames) {
		return nil, convErr(ConvErrIncompleteSource,
			"GOD header declares %d segments but %d are present", header.Segments, len(segNames))
	}
	g := &convGODSource{
		header: header, headerSize: st.Size(), segNames: segNames,
		openSegment: src.OpenSegment,
	}
	var segmentBytes int64
	for _, name := range segNames {
		sf, err := src.OpenSegment(name)
		if err != nil {
			return nil, convWrap(ConvErrIncompleteSource, err, "open GOD segment %s", name)
		}
		sst, err := sf.Stat()
		sf.Close()
		if err != nil {
			return nil, convWrap(ConvErrIO, err, "stat GOD segment %s", name)
		}
		if !sst.Mode().IsRegular() || sst.Size() == 0 {
			return nil, convErr(ConvErrIncompleteSource, "GOD segment %s is missing or empty", name)
		}
		g.segSizes = append(g.segSizes, sst.Size())
		segmentBytes += sst.Size()
	}
	if header.SegmentBytes != 0 && header.SegmentBytes != uint64(segmentBytes) {
		kind := ConvErrCorruptSource
		if uint64(segmentBytes) < header.SegmentBytes {
			kind = ConvErrIncompleteSource
		}
		return nil, convErr(kind, "GOD segments total %d bytes, header declares %d",
			segmentBytes, header.SegmentBytes)
	}
	if err := g.deriveLayout(); err != nil {
		return nil, err
	}
	return g, nil
}

// deriveLayout validates segment sizes against the block count and works
// out the stored partition size. The final segment's data length comes
// from its file size, so a short final block stays short.
func (g *convGODSource) deriveLayout() error {
	partCount := len(g.segSizes)
	for i := 0; i < partCount-1; i++ {
		if g.segSizes[i] != convGODFullPartSize {
			kind := ConvErrCorruptSource
			if g.segSizes[i] < convGODFullPartSize {
				kind = ConvErrIncompleteSource
			}
			return convErr(kind, "GOD segment Data%04d is %d bytes, a full segment is %d",
				i, g.segSizes[i], convGODFullPartSize)
		}
	}
	lastSize := g.segSizes[partCount-1]
	var lastData int64
	if g.header.BlocksAllocated > 0 {
		g.blockCount = uint64(g.header.BlocksAllocated)
		wantParts := int((g.blockCount + convGODBlocksPerPart - 1) / convGODBlocksPerPart)
		if wantParts != partCount {
			return convErr(ConvErrIncompleteSource,
				"GOD header allocates %d blocks (%d segments) but %d segments are present",
				g.blockCount, wantParts, partCount)
		}
		lastBlocks := g.blockCount - uint64(partCount-1)*convGODBlocksPerPart
		subs := (lastBlocks + convGODBlocksPerSub - 1) / convGODBlocksPerSub
		lastData = lastSize - int64(1+subs)*convGODBlockSize
		if lastData <= int64(lastBlocks-1)*convGODBlockSize || lastData > int64(lastBlocks)*convGODBlockSize {
			kind := ConvErrCorruptSource
			if lastData <= int64(lastBlocks-1)*convGODBlockSize {
				kind = ConvErrIncompleteSource
			}
			return convErr(kind,
				"final GOD segment holds %d data bytes for %d allocated blocks", lastData, lastBlocks)
		}
	} else {
		// No allocated-block count: derive subparts from the file size.
		subs := (lastSize - convGODBlockSize + convGODBlockSize + convGODSubDataSize - 1) /
			(convGODBlockSize + convGODSubDataSize)
		if subs < 1 || subs > convGODSubsPerPart {
			return convErr(ConvErrCorruptSource, "final GOD segment size %d is impossible", lastSize)
		}
		lastData = lastSize - (1+subs)*convGODBlockSize
		if lastData <= (subs-1)*convGODSubDataSize || lastData > subs*convGODSubDataSize {
			return convErr(ConvErrCorruptSource, "final GOD segment size %d is inconsistent", lastSize)
		}
		lastBlocks := uint64((lastData + convGODBlockSize - 1) / convGODBlockSize)
		g.blockCount = uint64(partCount-1)*convGODBlocksPerPart + lastBlocks
	}
	g.partitionSize = int64(partCount-1)*convGODBlocksPerPart*convGODBlockSize + lastData
	if g.partitionSize < (convVolDescSec+1)*convSectorSize {
		return convErr(ConvErrCorruptSource, "GOD partition is too small (%d bytes)", g.partitionSize)
	}
	return nil
}

// convSegmentLayout returns subpart count and data bytes for segment i.
func (g *convGODSource) segmentLayout(i int) (subs int, dataBytes int64) {
	if i < len(g.segSizes)-1 {
		return convGODSubsPerPart, convGODBlocksPerPart * convGODBlockSize
	}
	dataBytes = g.partitionSize - int64(i)*convGODBlocksPerPart*convGODBlockSize
	subs = int((dataBytes + convGODSubDataSize - 1) / convGODSubDataSize)
	return subs, dataBytes
}

func (g *convGODSource) readMHT(i int) (convHashList, error) {
	var mht convHashList
	f, err := g.openSegment(g.segNames[i])
	if err != nil {
		return mht, convWrap(ConvErrIncompleteSource, err, "open GOD segment %s", g.segNames[i])
	}
	defer f.Close()
	if _, err := io.ReadFull(f, mht.buf[:]); err != nil {
		return mht, convErr(ConvErrIncompleteSource, "GOD segment %s is truncated", g.segNames[i])
	}
	return mht, nil
}

// verifyRootHash checks the header root hash against the first MHT and
// the MHT chain links, without reading segment data.
func (g *convGODSource) verifyRootHash() error {
	mhts := make([]convHashList, len(g.segNames))
	for i := range g.segNames {
		mht, err := g.readMHT(i)
		if err != nil {
			return err
		}
		mhts[i] = mht
	}
	if digest := mhts[0].digest(); !bytes.Equal(digest[:], g.header.RootHash[:]) {
		return convErr(ConvErrCorruptSource, "GOD root hash does not match the first segment MHT")
	}
	for i := 0; i < len(mhts)-1; i++ {
		subs, _ := g.segmentLayout(i)
		want := mhts[i+1].digest()
		if !bytes.Equal(mhts[i].entry(subs), want[:]) {
			return convErr(ConvErrCorruptSource, "GOD MHT chain link from segment %d is broken", i)
		}
	}
	return nil
}

// verifyHashes streams every segment and checks SHT entries against data
// blocks, MHT entries against SHT blocks, the chain and the root hash.
// Unused hash-list padding is ignored.
func (g *convGODSource) verifyHashes(ctx context.Context, prog *convProgress) error {
	mhts := make([]convHashList, len(g.segNames))
	for i := range g.segNames {
		mht, err := g.readMHT(i)
		if err != nil {
			return err
		}
		mhts[i] = mht
	}
	if digest := mhts[0].digest(); !bytes.Equal(digest[:], g.header.RootHash[:]) {
		return convErr(ConvErrCorruptSource, "GOD root hash does not match the first segment MHT")
	}
	for i := 0; i < len(mhts)-1; i++ {
		subs, _ := g.segmentLayout(i)
		want := mhts[i+1].digest()
		if !bytes.Equal(mhts[i].entry(subs), want[:]) {
			return convErr(ConvErrCorruptSource, "GOD MHT chain link from segment %d is broken", i)
		}
	}
	block := make([]byte, convGODBlockSize)
	for i, name := range g.segNames {
		subs, dataBytes := g.segmentLayout(i)
		f, err := g.openSegment(name)
		if err != nil {
			return convWrap(ConvErrIncompleteSource, err, "open GOD segment %s", name)
		}
		err = func() error {
			if _, err := f.Seek(convGODBlockSize, io.SeekStart); err != nil {
				return convWrap(ConvErrIO, err, "seek GOD segment %s", name)
			}
			remaining := dataBytes
			for s := 0; s < subs; s++ {
				if err := convCtxErr(ctx); err != nil {
					return err
				}
				var sht convHashList
				if _, err := io.ReadFull(f, sht.buf[:]); err != nil {
					return convErr(ConvErrIncompleteSource, "GOD segment %s is truncated", name)
				}
				shtDigest := sha1.Sum(sht.buf[:])
				if !bytes.Equal(mhts[i].entry(s), shtDigest[:]) {
					return convErr(ConvErrCorruptSource,
						"GOD segment %s subpart %d hash table does not match its MHT entry", name, s)
				}
				subData := min(int64(convGODSubDataSize), remaining)
				blocks := int((subData + convGODBlockSize - 1) / convGODBlockSize)
				for b := 0; b < blocks; b++ {
					want := min(int64(convGODBlockSize), subData-int64(b)*convGODBlockSize)
					if _, err := io.ReadFull(f, block[:want]); err != nil {
						return convErr(ConvErrIncompleteSource, "GOD segment %s is truncated", name)
					}
					digest := sha1.Sum(block[:want])
					if !bytes.Equal(sht.entry(b), digest[:]) {
						return convErr(ConvErrCorruptSource,
							"GOD segment %s subpart %d block %d fails its hash check", name, s, b)
					}
					prog.add(want)
				}
				remaining -= subData
			}
			return nil
		}()
		f.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// convGODReader is a random-access view of the stored partition that
// strips hash blocks on the fly, caching one open segment at a time.
type convGODReader struct {
	g      *convGODSource
	cur    *os.File
	curIdx int
}

func (r *convGODReader) Size() int64 { return r.g.partitionSize }

func (r *convGODReader) Close() {
	if r.cur != nil {
		r.cur.Close()
		r.cur = nil
		r.curIdx = -1
	}
}

func (r *convGODReader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, convErr(ConvErrCorruptSource, "negative partition offset %d", off)
	}
	if off >= r.g.partitionSize {
		return 0, io.EOF
	}
	total := 0
	for total < len(p) && off+int64(total) < r.g.partitionSize {
		pos := off + int64(total)
		partIdx := int(pos / (convGODBlocksPerPart * convGODBlockSize))
		withinPart := pos % (convGODBlocksPerPart * convGODBlockSize)
		sub := withinPart / convGODSubDataSize
		withinSub := withinPart % convGODSubDataSize
		segOff := convGODBlockSize + sub*(convGODBlockSize+convGODSubDataSize) + convGODBlockSize + withinSub
		chunk := min(int64(len(p)-total), convGODSubDataSize-withinSub, r.g.partitionSize-pos)
		if r.cur == nil || r.curIdx != partIdx {
			r.Close()
			f, err := r.g.openSegment(r.g.segNames[partIdx])
			if err != nil {
				return total, convWrap(ConvErrIncompleteSource, err, "open GOD segment %s", r.g.segNames[partIdx])
			}
			r.cur, r.curIdx = f, partIdx
		}
		n, err := r.cur.ReadAt(p[total:total+int(chunk)], segOff)
		total += n
		if int64(n) < chunk {
			if err != nil && !errors.Is(err, io.EOF) {
				return total, convWrap(ConvErrIO, err, "read GOD segment %s", r.g.segNames[partIdx])
			}
			return total, convErr(ConvErrIncompleteSource, "GOD segment %s is truncated", r.g.segNames[partIdx])
		}
	}
	if total < len(p) {
		return total, io.EOF
	}
	return total, nil
}

// convParseGODDisc parses the stored partition and cross-checks the
// executable identity against the header.
func (g *convGODSource) parseDisc() (*convDisc, *convGODReader, error) {
	reader := &convGODReader{g: g, curIdx: -1}
	disc, err := convParseDisc(reader, "GOD", 0, g.partitionSize)
	if err != nil {
		reader.Close()
		return nil, nil, err
	}
	if disc.exec.TitleID != g.header.Exec.TitleID || disc.exec.MediaID != g.header.Exec.MediaID {
		reader.Close()
		return nil, nil, convErr(ConvErrCorruptSource,
			"GOD header identity %s/%s does not match partition executable %s/%s",
			g.header.Exec.titleHex(), g.header.Exec.mediaHex(),
			disc.exec.titleHex(), disc.exec.mediaHex())
	}
	return disc, reader, nil
}

func convProbeGOD(src ConversionSource) (ConversionProbe, error) {
	g, err := convOpenGODSource(src)
	if err != nil {
		return ConversionProbe{}, err
	}
	probe := ConversionProbe{
		Kind: "god", Format: FormatGOD,
		TitleID: g.header.Exec.titleHex(), MediaID: g.header.Exec.mediaHex(),
		Disc: int(g.header.Exec.Disc), Discs: int(g.header.Exec.Discs),
		Name: g.header.Name, SizeBytes: g.headerSize,
		SegmentCount: len(g.segNames), FileCount: len(g.segNames) + 1,
		PartitionFormat: "GOD", UsedBytes: g.partitionSize,
	}
	if probe.Name == "" {
		probe.Name = src.Name
	}
	for _, s := range g.segSizes {
		probe.SizeBytes += s
	}
	if err := g.verifyRootHash(); err != nil {
		probe.Issues = append(probe.Issues, err.Error())
	}
	disc, reader, err := g.parseDisc()
	if err != nil {
		probe.Issues = append(probe.Issues, err.Error())
		return probe, nil
	}
	defer reader.Close()
	probe.UsedBytes = disc.usedBytes
	if disc.exec.Disc != g.header.Exec.Disc || disc.exec.Discs != g.header.Exec.Discs {
		probe.Issues = append(probe.Issues, "GOD header disc numbers do not match the partition executable")
	}
	return probe, nil
}

func convFromGOD(ctx context.Context, src ConversionSource, route ConversionRoute, dest string, prog *convProgress) (ConversionResult, error) {
	g, err := convOpenGODSource(src)
	if err != nil {
		return ConversionResult{}, err
	}
	// Full hash verification first: never extract or rebuild from a
	// package whose data does not match its hash chain.
	prog.total = g.partitionSize * 2
	if err := g.verifyHashes(ctx, prog); err != nil {
		return ConversionResult{}, err
	}
	disc, reader, err := g.parseDisc()
	if err != nil {
		return ConversionResult{}, err
	}
	defer reader.Close()
	switch route {
	case RouteGODToXEX:
		prog.total = prog.done + convTreeFileBytes(disc.root)
		return convExtractToResult(ctx, disc, route, dest, prog)
	case RouteGODToISO:
		// Reconstructed ISO layout: the stored game partition is placed
		// at the standard XGD3 offset (0x02080000, the smallest nonzero
		// standard offset) with a zero-filled prefix, like GOD2ISO-style
		// rebuilders. GOD stores only the game partition, so the video
		// and security partitions of the original disc cannot be
		// restored: the result is a structurally valid image whose game
		// partition probes and extracts identically, but it is not
		// bit-perfect, not the original ISO, and not suitable where
		// original-disc authentication data is required. The prefix is
		// sparse where the filesystem supports it.
		name := convOutputBase(disc.exec) + "-reconstructed.iso"
		outPath := filepath.Join(dest, name)
		out, err := convCreateFile(outPath)
		if err != nil {
			return ConversionResult{}, err
		}
		totalSize := int64(convXGD3Offset) + g.partitionSize
		h := sha256.New()
		err = func() error {
			if err := out.Truncate(totalSize); err != nil {
				return convWrap(ConvErrIO, err, "size reconstructed ISO")
			}
			// Hash the zero prefix without writing it.
			zeros := make([]byte, convCopyBufSize)
			for remaining := int64(convXGD3Offset); remaining > 0; {
				if err := convCtxErr(ctx); err != nil {
					return err
				}
				n := min(int64(len(zeros)), remaining)
				_, _ = h.Write(zeros[:n])
				remaining -= n
			}
			if _, err := out.Seek(convXGD3Offset, io.SeekStart); err != nil {
				return convWrap(ConvErrIO, err, "seek reconstructed ISO")
			}
			return convCopyRange(ctx, reader, 0, g.partitionSize, out, h, prog)
		}()
		closeErr := out.Close()
		if err != nil {
			return ConversionResult{}, err
		}
		if closeErr != nil {
			return ConversionResult{}, convWrap(ConvErrIO, closeErr, "close reconstructed ISO")
		}
		result := convResult(route, FormatISOReconstructed, disc.exec)
		result.OutputPath = name
		result.Paths = []string{name}
		result.SizeBytes = totalSize
		result.SHA256 = convSHA256Hex(h)
		result.SHA256Kind = "file"
		result.FileCount = 1
		result.Notes = []string{
			"Reconstructed ISO: game partition at the XGD3 offset with zero-filled video/security partitions. Not bit-perfect and not the original disc image.",
		}
		if err := convVerifyOutput(dest, result); err != nil {
			return ConversionResult{}, err
		}
		return result, nil
	}
	return ConversionResult{}, convErr(ConvErrUnsupportedRoute, "route %s is not a GOD route", route)
}

// convVerifyGODPath verifies a GOD package on disk. Path may be the header
// file or a directory containing exactly one package.
func convVerifyGODPath(path string) (ConversionVerification, error) {
	v := ConversionVerification{Format: FormatGOD}
	headerPath, err := convFindGODHeader(path)
	if err != nil {
		v.Issues = append(v.Issues, err.Error())
		return v, nil
	}
	dataDir := headerPath + ".data"
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		v.Issues = append(v.Issues, fmt.Sprintf("missing GOD data directory: %v", err))
		return v, nil
	}
	var segNames []string
	for _, e := range entries {
		if convSegmentName.MatchString(e.Name()) && e.Type().IsRegular() {
			segNames = append(segNames, e.Name())
		} else {
			v.Issues = append(v.Issues, fmt.Sprintf("unexpected entry %q in GOD data directory", e.Name()))
		}
	}
	sort.Strings(segNames)
	src := ConversionSource{
		Kind:     "god",
		Segments: segNames,
		Open:     func() (*os.File, error) { return os.Open(headerPath) },
		OpenSegment: func(name string) (*os.File, error) {
			if !convSegmentName.MatchString(name) {
				return nil, fmt.Errorf("invalid segment name %q", name)
			}
			return os.Open(filepath.Join(dataDir, name))
		},
	}
	g, err := convOpenGODSource(src)
	if err != nil {
		v.Issues = append(v.Issues, err.Error())
		return v, nil
	}
	v.TitleID, v.MediaID = g.header.Exec.titleHex(), g.header.Exec.mediaHex()
	v.Disc, v.Discs = int(g.header.Exec.Disc), int(g.header.Exec.Discs)
	v.SizeBytes = g.headerSize
	for _, s := range g.segSizes {
		v.SizeBytes += s
	}
	v.FileCount = len(g.segNames) + 1
	if err := g.verifyRootHash(); err != nil {
		v.Issues = append(v.Issues, err.Error())
	}
	disc, reader, err := g.parseDisc()
	if err != nil {
		v.Issues = append(v.Issues, err.Error())
		return v, nil
	}
	reader.Close()
	if disc.exec.Disc != g.header.Exec.Disc {
		v.Issues = append(v.Issues, "GOD header disc does not match the partition executable")
	}
	v.Valid = len(v.Issues) == 0
	return v, nil
}

func convFindGODHeader(path string) (string, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return "", convWrap(ConvErrIO, err, "stat GOD output")
	}
	if st.Mode().IsRegular() {
		return path, nil
	}
	if !st.IsDir() {
		return "", convErr(ConvErrOutputInvalid, "GOD output is not a file or directory")
	}
	// Directory form: find header files with a sibling .data directory,
	// at most a few levels down (TitleID/00007000/<header>).
	var candidates []string
	err = filepath.WalkDir(path, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(path, p)
		if d.IsDir() {
			if rel != "." && strings.Count(rel, string(filepath.Separator)) >= 3 {
				return filepath.SkipDir
			}
			if strings.HasSuffix(strings.ToLower(d.Name()), ".data") {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() {
			if info, err := os.Lstat(p + ".data"); err == nil && info.IsDir() {
				candidates = append(candidates, p)
			}
		}
		return nil
	})
	if err != nil {
		return "", convWrap(ConvErrIO, err, "search GOD output directory")
	}
	if len(candidates) != 1 {
		return "", convErr(ConvErrOutputInvalid,
			"expected exactly one GOD package in directory, found %d", len(candidates))
	}
	return candidates[0], nil
}
