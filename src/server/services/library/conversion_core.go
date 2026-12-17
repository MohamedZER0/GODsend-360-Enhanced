package library

// Native conversion core (Phase 5C).
//
// This file, conversion_god.go and conversion_xdvdfs.go implement a clean,
// self-contained converter between the formats the NAS library manages:
// GOD (SVOD) packages, Xbox/Xbox 360 disc images (ISO/XISO) and extracted
// XEX folders. It replaces the legacy converter in src/server/utils for the
// NAS build (utils is not in the NAS image; services/library is).
//
// Format knowledge (GOD block/hash layout, XDVDFS directory tables, XEX2/XBE
// execution-info blocks, STFS/SVOD header fields) follows the legacy
// converter, which in turn follows iliazeus/iso2god-rs (MIT) and the
// XDVDFS layout read by XboxDev/extract-xiso. No third-party code or binary
// template is embedded: the GOD header is constructed programmatically
// (see buildConvGODHeader in conversion_god.go).
//
// Safety model: sources are opened only through caller-supplied callbacks
// (or a caller-validated extracted directory), all names taken from disc
// images are strictly sanitised before they touch the filesystem, every
// extent is bounds-checked against the image size, short reads are errors,
// and file/entry/depth counts are capped. Convert writes only inside a
// fresh, empty destination directory owned by the caller and removes its
// partial output on failure. Nothing here signs packages, alters
// signatures/licensing/DRM, or talks to a console or the network.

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
	"unicode/utf8"
)

// ConversionFormat identifies a container format handled by the core.
type ConversionFormat string

const (
	FormatGOD              ConversionFormat = "god"
	FormatISOReconstructed ConversionFormat = "iso-reconstructed"
	FormatXISOTrimmed      ConversionFormat = "xiso-trimmed"
	FormatXEXExtracted     ConversionFormat = "xex-extracted"
	FormatISOOriginal      ConversionFormat = "iso-original"
	FormatZAR              ConversionFormat = "zar"
)

// ConversionRoute identifies one conversion direction.
type ConversionRoute string

const (
	RouteGODToISO  ConversionRoute = "god-to-iso"
	RouteGODToXEX  ConversionRoute = "god-to-xex"
	RouteISOToGOD  ConversionRoute = "iso-to-god"
	RouteISOToXEX  ConversionRoute = "iso-to-xex"
	RouteISOToXISO ConversionRoute = "iso-to-xiso"
	RouteXEXToXISO ConversionRoute = "xex-to-xiso"
	RouteXEXToGOD  ConversionRoute = "xex-to-god"
	// RouteISOToZAR is registered but unavailable: there is no native ZAR
	// writer. ZAR output remains the Compressatorium/external-tool path.
	RouteISOToZAR ConversionRoute = "iso-to-zar"
)

// ConversionRouteInfo describes a route for UI/job-engine presentation.
type ConversionRouteInfo struct {
	Route        ConversionRoute
	SourceKind   string // "god", "iso" or "xex"
	SourceFormat ConversionFormat
	TargetFormat ConversionFormat
	Label        string
	Description  string
	Available    bool
	// UnavailableReason is set when Available is false.
	UnavailableReason string
	// ReasonKind classifies UnavailableReason ("" when available):
	// disabled, not_configured, missing_mapping, missing_binary,
	// unsupported_version, invalid_credentials, provider_unavailable.
	ReasonKind string
	// Providers lists per-provider availability for routes that can
	// run natively and/or via Compressatorium (iso-to-xiso, iso-to-zar).
	Providers []ConversionProviderOption
}

// ConversionProviderOption is one provider's availability for a route.
// State is connected, configured, available or unsupported.
type ConversionProviderOption struct {
	Provider   string // native | compressatorium
	Available  bool
	State      string
	ReasonKind string
	Reason     string
}

var conversionRoutes = []ConversionRouteInfo{
	{Route: RouteISOToGOD, SourceKind: "iso", SourceFormat: FormatISOOriginal, TargetFormat: FormatGOD,
		Label: "ISO to GOD", Description: "Convert a disc image to a Games on Demand package (game partition trimmed to the last used sector).", Available: true},
	{Route: RouteISOToXEX, SourceKind: "iso", SourceFormat: FormatISOOriginal, TargetFormat: FormatXEXExtracted,
		Label: "ISO to extracted XEX", Description: "Extract the game partition file tree (default.xex at the root).", Available: true},
	{Route: RouteISOToXISO, SourceKind: "iso", SourceFormat: FormatISOOriginal, TargetFormat: FormatXISOTrimmed,
		Label: "ISO to trimmed XISO", Description: "Keep only the game partition, trimmed to the last used sector.", Available: true},
	{Route: RouteGODToISO, SourceKind: "god", SourceFormat: FormatGOD, TargetFormat: FormatISOReconstructed,
		Label: "GOD to reconstructed ISO", Description: "Rebuild a disc image with the stored game partition at the XGD3 offset. Video/security partitions are zero-filled; not bit-perfect.", Available: true},
	{Route: RouteGODToXEX, SourceKind: "god", SourceFormat: FormatGOD, TargetFormat: FormatXEXExtracted,
		Label: "GOD to extracted XEX", Description: "Verify the GOD hash chain and extract the game partition file tree.", Available: true},
	{Route: RouteXEXToXISO, SourceKind: "xex", SourceFormat: FormatXEXExtracted, TargetFormat: FormatXISOTrimmed,
		Label: "Extracted XEX to XISO", Description: "Build an XDVDFS image from an extracted folder.", Available: true},
	{Route: RouteXEXToGOD, SourceKind: "xex", SourceFormat: FormatXEXExtracted, TargetFormat: FormatGOD,
		Label: "Extracted XEX to GOD", Description: "Build an XISO from an extracted folder, then convert it to a GOD package.", Available: true},
	{Route: RouteISOToZAR, SourceKind: "iso", SourceFormat: FormatISOOriginal, TargetFormat: FormatZAR,
		Label: "ISO to ZAR", Description: "Compress a disc image to ZAR.", Available: false,
		UnavailableReason: "No native ZAR writer; use the Compressatorium/external tool path."},
}

// ConversionRoutes returns the route registry in presentation order.
func ConversionRoutes() []ConversionRouteInfo {
	return slices.Clone(conversionRoutes)
}

func convRouteInfo(route ConversionRoute) (ConversionRouteInfo, bool) {
	for _, r := range conversionRoutes {
		if r.Route == route {
			return r, true
		}
	}
	return ConversionRouteInfo{}, false
}

// ConversionErrorKind classifies conversion failures for the job engine.
type ConversionErrorKind string

const (
	ConvErrUnsupportedSource ConversionErrorKind = "unsupported_source"
	ConvErrCorruptSource     ConversionErrorKind = "corrupt_source"
	ConvErrIncompleteSource  ConversionErrorKind = "incomplete_source"
	ConvErrUnsupportedRoute  ConversionErrorKind = "unsupported_route"
	ConvErrIO                ConversionErrorKind = "io_error"
	ConvErrCancelled         ConversionErrorKind = "cancelled"
	ConvErrOutputInvalid     ConversionErrorKind = "output_invalid"
)

// ConversionError is the typed error returned by the conversion core.
type ConversionError struct {
	Kind ConversionErrorKind
	Msg  string
	Err  error
}

func (e *ConversionError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %s: %v", e.Kind, e.Msg, e.Err)
	}
	return fmt.Sprintf("%s: %s", e.Kind, e.Msg)
}

func (e *ConversionError) Unwrap() error { return e.Err }

func convErr(kind ConversionErrorKind, format string, args ...any) error {
	return &ConversionError{Kind: kind, Msg: fmt.Sprintf(format, args...)}
}

func convWrap(kind ConversionErrorKind, err error, format string, args ...any) error {
	return &ConversionError{Kind: kind, Msg: fmt.Sprintf(format, args...), Err: err}
}

// convCtxErr maps context cancellation to a typed error.
func convCtxErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return &ConversionError{Kind: ConvErrCancelled, Msg: "conversion cancelled", Err: err}
	}
	return nil
}

// ConversionSource describes one conversion input.
//
// Kind selects which fields are used:
//   - "iso": Open returns the disc image file.
//   - "god": Open returns the GOD header file; Segments lists the data
//     segment names ("Data0000", ...) in order and OpenSegment opens one by
//     name. If Segments is empty the names are derived from the segment
//     count declared in the header.
//   - "xex": RootDir is the extracted folder (default.xex/default.xbe at
//     its root). The caller must already have validated that RootDir is an
//     absolute path under an authorised root (workspace/output/downloads);
//     the core still rejects symlinks, special files and unsafe names
//     while reading it.
//
// TitleID/MediaID/Disc/Discs/Name/Size are advisory catalog metadata. The
// core verifies identity from the content itself and reports mismatches as
// probe issues; Result always carries the content-verified values. Name is
// used as the GOD display title when converting to GOD.
//
// Files returned by Open/OpenSegment are owned and closed by the core.
type ConversionSource struct {
	Kind    string
	TitleID string
	MediaID string
	Disc    int
	Discs   int
	Name    string
	Size    int64

	Open        func() (*os.File, error)
	Segments    []string
	OpenSegment func(name string) (*os.File, error)
	RootDir     string
}

// ConversionResult describes a completed conversion. Paths are slash-separated
// paths relative to the destination directory; OutputPath is the primary one
// (the GOD header file, the image file, or the extracted folder).
type ConversionResult struct {
	Route      ConversionRoute
	Format     ConversionFormat
	OutputPath string
	Paths      []string
	SizeBytes  int64
	// SHA256 is the hex digest of the single output file, or for multi-file
	// outputs a manifest/header digest; SHA256Kind says which:
	// "file", "god-header" (the header, whose root hash chains all segment
	// data) or "manifest" (sorted "path\tsize\tsha256" lines).
	SHA256     string
	SHA256Kind string
	// Identity verified from the converted content.
	TitleID string
	MediaID string
	Disc    int
	Discs   int
	// FileCount counts output files (GOD header + segments, extracted
	// files, or 1 for a single image).
	FileCount int
	// Notes records format limitations the caller should surface, e.g.
	// trimming or reconstructed-ISO caveats.
	Notes []string
}

// ConversionProbe is the result of inspecting a source without converting.
type ConversionProbe struct {
	Kind   string
	Format ConversionFormat
	// Identity verified from the content.
	TitleID string
	MediaID string
	Disc    int
	Discs   int
	Name    string
	// SizeBytes is the image size, GOD header+segments size, or total
	// extracted file bytes.
	SizeBytes int64
	FileCount int
	// SegmentCount is set for GOD sources.
	SegmentCount int
	// PartitionFormat ("XSF", "XGD1", "XGD2", "XGD3") and
	// PartitionOffset/UsedBytes describe the game partition for disc
	// images; for GOD they describe the stored partition.
	PartitionFormat string
	PartitionOffset int64
	UsedBytes       int64
	Issues          []string
	// Routes lists the registry routes applicable to this source kind.
	Routes []ConversionRouteInfo
}

// ConversionVerification is the result of structurally validating an output.
type ConversionVerification struct {
	Format    ConversionFormat
	Valid     bool
	TitleID   string
	MediaID   string
	Disc      int
	Discs     int
	SizeBytes int64
	FileCount int
	Issues    []string
}

// Bounds applied to untrusted disc/folder content.
const (
	convMaxEntries   = 200000 // total XDVDFS/folder entries
	convMaxDepth     = 32
	convMaxDirTable  = 32 << 20 // bytes per XDVDFS directory table
	convExecReadMax  = 65536
	convCopyBufSize  = 256 << 10
	convMaxNameBytes = 255
)

// convProgress reports bytes of primary data processed. Totals are estimates
// of the work for the route (e.g. GOD verification plus output); done is
// clamped to total and a final done==total call is made on success.
type convProgress struct {
	fn    func(done, total int64)
	done  int64
	total int64
}

func (p *convProgress) add(n int64) {
	if p == nil {
		return
	}
	p.done += n
	if p.fn != nil && p.total > 0 {
		p.fn(min(p.done, p.total), p.total)
	}
}

func (p *convProgress) finish() {
	if p != nil && p.fn != nil && p.total > 0 {
		p.fn(p.total, p.total)
	}
}

// Convert runs one route from src into destDir.
//
// destDir must be an existing, empty directory owned by the caller; output
// is written inside it with deterministic content-derived names. On failure
// (including cancellation) partial output inside destDir is removed.
// progress, if non-nil, is called with bytes processed / estimated total.
func Convert(ctx context.Context, src ConversionSource, route ConversionRoute, destDir string, progress func(done, total int64)) (ConversionResult, error) {
	info, ok := convRouteInfo(route)
	if !ok {
		return ConversionResult{}, convErr(ConvErrUnsupportedRoute, "unknown conversion route %q", route)
	}
	if !info.Available {
		return ConversionResult{}, convErr(ConvErrUnsupportedRoute, "route %s is unavailable: %s", route, info.UnavailableReason)
	}
	if src.Kind != info.SourceKind {
		return ConversionResult{}, convErr(ConvErrUnsupportedRoute,
			"route %s needs a %q source, got %q", route, info.SourceKind, src.Kind)
	}
	if err := convCtxErr(ctx); err != nil {
		return ConversionResult{}, err
	}
	dest, err := convPrepareDest(destDir)
	if err != nil {
		return ConversionResult{}, err
	}
	prog := &convProgress{fn: progress}
	var result ConversionResult
	switch route {
	case RouteISOToGOD, RouteISOToXEX, RouteISOToXISO:
		result, err = convFromISO(ctx, src, route, dest, prog)
	case RouteGODToISO, RouteGODToXEX:
		result, err = convFromGOD(ctx, src, route, dest, prog)
	case RouteXEXToXISO, RouteXEXToGOD:
		result, err = convFromXEX(ctx, src, route, dest, prog)
	}
	if err != nil {
		convCleanDest(dest)
		if ctxErr := convCtxErr(ctx); ctxErr != nil && !errors.Is(err, context.Canceled) {
			// A failure racing with cancellation is reported as cancelled
			// only when the underlying error is not already typed.
			var ce *ConversionError
			if !errors.As(err, &ce) {
				return ConversionResult{}, ctxErr
			}
		}
		return ConversionResult{}, err
	}
	prog.finish()
	return result, nil
}

func convPrepareDest(destDir string) (string, error) {
	if destDir == "" {
		return "", convErr(ConvErrOutputInvalid, "destination directory is empty")
	}
	abs, err := filepath.Abs(destDir)
	if err != nil {
		return "", convWrap(ConvErrIO, err, "resolve destination directory")
	}
	st, err := os.Lstat(abs)
	if err != nil {
		return "", convWrap(ConvErrIO, err, "stat destination directory")
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return "", convErr(ConvErrOutputInvalid, "destination is not a plain directory")
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return "", convWrap(ConvErrIO, err, "read destination directory")
	}
	if len(entries) != 0 {
		return "", convErr(ConvErrOutputInvalid, "destination directory is not empty")
	}
	return abs, nil
}

// convCleanDest removes everything Convert created inside dest. The
// destination was verified empty before work started, so every entry is
// ours. Best effort: the caller owns the directory either way.
func convCleanDest(dest string) {
	entries, err := os.ReadDir(dest)
	if err != nil {
		return
	}
	for _, e := range entries {
		_ = os.RemoveAll(filepath.Join(dest, e.Name()))
	}
}

// convOutputBase is the deterministic, content-derived output name stem.
func convOutputBase(exec convExecInfo) string {
	base := exec.titleHex() + "-" + exec.mediaHex()
	if exec.Discs > 1 {
		base += fmt.Sprintf("-disc%d", exec.Disc)
	}
	return base
}

func convResult(route ConversionRoute, format ConversionFormat, exec convExecInfo) ConversionResult {
	return ConversionResult{
		Route: route, Format: format,
		TitleID: exec.titleHex(), MediaID: exec.mediaHex(),
		Disc: int(exec.Disc), Discs: int(exec.Discs),
	}
}

// convVerifyOutput runs structural verification of a just-written output and
// converts a failure into an output_invalid error.
func convVerifyOutput(dest string, result ConversionResult) error {
	v, err := VerifyConversionOutput(filepath.Join(dest, filepath.FromSlash(result.OutputPath)), result.Format)
	if err != nil {
		return convWrap(ConvErrOutputInvalid, err, "verify conversion output")
	}
	if !v.Valid {
		return convErr(ConvErrOutputInvalid, "conversion output failed verification: %s", strings.Join(v.Issues, "; "))
	}
	if v.TitleID != result.TitleID || v.MediaID != result.MediaID {
		return convErr(ConvErrOutputInvalid,
			"conversion output identity %s/%s does not match source %s/%s",
			v.TitleID, v.MediaID, result.TitleID, result.MediaID)
	}
	return nil
}

// ProbeConversionSource inspects a source and reports its verified identity,
// structure and applicable routes. A typed error is returned when the source
// cannot be probed at all; lesser problems are listed in Issues.
func ProbeConversionSource(src ConversionSource) (ConversionProbe, error) {
	var probe ConversionProbe
	var err error
	switch src.Kind {
	case "iso":
		probe, err = convProbeISO(src)
	case "god":
		probe, err = convProbeGOD(src)
	case "xex":
		probe, err = convProbeXEX(src)
	default:
		return ConversionProbe{}, convErr(ConvErrUnsupportedSource, "unknown source kind %q", src.Kind)
	}
	if err != nil {
		return ConversionProbe{}, err
	}
	for _, r := range conversionRoutes {
		if r.SourceKind == src.Kind {
			probe.Routes = append(probe.Routes, r)
		}
	}
	// Advisory catalog metadata mismatches are issues, not failures: the
	// content identity wins.
	if src.TitleID != "" && !strings.EqualFold(src.TitleID, probe.TitleID) {
		probe.Issues = append(probe.Issues,
			fmt.Sprintf("declared title ID %s does not match content title ID %s", strings.ToUpper(src.TitleID), probe.TitleID))
	}
	if src.MediaID != "" && !strings.EqualFold(src.MediaID, probe.MediaID) {
		probe.Issues = append(probe.Issues,
			fmt.Sprintf("declared media ID %s does not match content media ID %s", strings.ToUpper(src.MediaID), probe.MediaID))
	}
	if src.Disc > 0 && src.Disc != probe.Disc {
		probe.Issues = append(probe.Issues,
			fmt.Sprintf("declared disc %d does not match content disc %d", src.Disc, probe.Disc))
	}
	return probe, nil
}

// VerifyConversionOutput structurally validates a conversion output at path.
//
// For FormatGOD, path is the header file (its sibling "<header>.data"
// directory holds the segments) or a directory containing exactly one GOD
// package (e.g. the TitleID folder). For FormatXEXExtracted, path is the
// extracted folder. For the image formats, path is the image file.
// Structural problems are reported via Valid/Issues; an error is returned
// only for I/O failures or an unsupported format. GOD verification checks
// header/segment structure and the root hash, and probes the stored
// partition's executable; full hash-chain verification happens when a GOD
// package is used as a conversion source.
func VerifyConversionOutput(path string, format ConversionFormat) (ConversionVerification, error) {
	switch format {
	case FormatGOD:
		return convVerifyGODPath(path)
	case FormatXEXExtracted:
		return convVerifyXEXPath(path)
	case FormatISOOriginal, FormatISOReconstructed, FormatXISOTrimmed:
		return convVerifyImagePath(path, format)
	default:
		return ConversionVerification{}, convErr(ConvErrUnsupportedRoute, "cannot verify format %q", format)
	}
}

// --- shared helpers ---

// convValidateName rejects names that are unsafe or unrepresentable on the
// target filesystem / in XDVDFS. It is applied to every name read from a
// disc image and every name read from an extracted folder.
func convValidateName(name string) error {
	if name == "" || name == "." || name == ".." {
		return convErr(ConvErrCorruptSource, "unsafe file name %q", name)
	}
	if len(name) > convMaxNameBytes {
		return convErr(ConvErrCorruptSource, "file name too long (%d bytes)", len(name))
	}
	if strings.TrimRight(name, " .") != name || strings.HasPrefix(name, " ") {
		return convErr(ConvErrCorruptSource, "unsafe file name %q (leading/trailing space or dot)", name)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(`/\:*?"<>|`, r) {
			return convErr(ConvErrCorruptSource, "unsafe file name %q", name)
		}
	}
	// Reject invalid UTF-8 (disc names are ASCII in practice).
	if !utf8.ValidString(name) {
		return convErr(ConvErrCorruptSource, "file name %q is not valid UTF-8", name)
	}
	return nil
}

// convCopyRange streams n bytes from r at off to w, hashing if h is set and
// reporting progress. A short read is an incomplete-source error.
func convCopyRange(ctx context.Context, r io.ReaderAt, off, n int64, w io.Writer, h io.Writer, prog *convProgress) error {
	buf := make([]byte, convCopyBufSize)
	var done int64
	for done < n {
		if err := convCtxErr(ctx); err != nil {
			return err
		}
		want := min(int64(len(buf)), n-done)
		read, err := r.ReadAt(buf[:want], off+done)
		if int64(read) < want {
			if err != nil && !errors.Is(err, io.EOF) {
				return convWrap(ConvErrIO, err, "read source at offset %d", off+done)
			}
			return convErr(ConvErrIncompleteSource,
				"source ended %d bytes early at offset %d", want-int64(read), off+done)
		}
		if _, err := w.Write(buf[:want]); err != nil {
			return convWrap(ConvErrIO, err, "write output")
		}
		if h != nil {
			_, _ = h.Write(buf[:want])
		}
		done += want
		prog.add(want)
	}
	return nil
}

// convCreateFile creates a new output file, refusing to overwrite.
func convCreateFile(name string) (*os.File, error) {
	f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return nil, convWrap(ConvErrIO, err, "create output file %s", filepath.Base(name))
	}
	return f, nil
}

func convSHA256Hex(h interface{ Sum([]byte) []byte }) string {
	return fmt.Sprintf("%x", h.Sum(nil))
}

// convManifestHash hashes sorted "path\tsize\tsha256" lines.
func convManifestHash(lines []string) string {
	sorted := slices.Clone(lines)
	slices.Sort(sorted)
	h := sha256.New()
	for _, line := range sorted {
		fmt.Fprintln(h, line)
	}
	return convSHA256Hex(h)
}
