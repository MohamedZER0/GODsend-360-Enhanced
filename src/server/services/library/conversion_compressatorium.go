package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// Compressatorium is an optional external service the operator runs
// themselves. It has no GOD mode and no upload API: it operates on a
// file_path inside a volume shared with this server. The library is
// never shared; sources are staged into the workspace first and the
// result is imported back into the output inventory after hashing.
// The library package does not import the HTTP client: the server
// adapts services/metadata to CompressatoriumClient, exactly like the
// title-update providers. Errors carry sanitized kinds only.

// CompressatoriumCapability details one route's external-tool state.
type CompressatoriumCapability struct {
	Route      string `json:"route"`
	Tool       string `json:"tool"`
	Mode       string `json:"mode"`
	Available  bool   `json:"available"`
	ReasonKind string `json:"reasonKind"`
	Reason     string `json:"reason"`
}

// CompressatoriumMappingStatus is one path mapping's validation.
type CompressatoriumMappingStatus struct {
	Local      string
	Remote     string
	OK         bool
	ReasonKind string
	Reason     string
}

// CompressatoriumStatus is the result of a connection test.
type CompressatoriumStatus struct {
	Version      string
	Capabilities []string // route ids: "iso-to-zar", "iso-to-xiso-external"
	Details      []CompressatoriumCapability
}

// CompressatoriumJobState is one external job's normalized state.
type CompressatoriumJobState struct {
	Status     string // queued, running, completed, failed, cancelled
	Progress   int    // 0-100, -1 unknown
	OutputPath string // remote path, may be empty
	ErrorKind  string
}

// CompressatoriumClient is the narrow provider surface the engine needs.
type CompressatoriumClient interface {
	Test(ctx context.Context) (CompressatoriumStatus, error)
	Submit(ctx context.Context, remotePath, mode string) (string, error)
	Poll(ctx context.Context, jobID string) (CompressatoriumJobState, error)
	Cancel(ctx context.Context, jobID string) error
}

// CompressatoriumTestResult is returned by the test endpoint.
type CompressatoriumTestResult struct {
	OK              bool
	Version         string
	Capabilities    []string
	Details         []CompressatoriumCapability
	MappingStatuses []CompressatoriumMappingStatus
	State           string
	Error           string
}

// TestCompressatorium probes the configured service (even while the
// provider is disabled, so operators can validate before enabling),
// persists capabilities/detail/last-test state, validates path
// mappings (local exists/writable probe, never touching the
// library), and never returns the token or raw provider errors.
func (e *ConversionEngine) TestCompressatorium(ctx context.Context) (CompressatoriumTestResult, error) {
	settings, err := e.idx.ConversionSettings(ctx)
	if err != nil {
		return CompressatoriumTestResult{}, err
	}
	result := CompressatoriumTestResult{
		Capabilities: []string{}, Details: []CompressatoriumCapability{},
		MappingStatuses: e.mappingStatuses(settings, true),
	}
	fail := func(kind string, details []CompressatoriumCapability, version string) (CompressatoriumTestResult, error) {
		result.Error = kind
		result.Version = sanitizeConversionText(version, 64)
		if details != nil {
			result.Details = details
		}
		e.persistCompressatoriumTest(ctx, result, []string{}, result.Details)
		if refreshed, err := e.idx.ConversionSettings(ctx); err == nil {
			result.State = compressatoriumState(refreshed)
		}
		return result, nil
	}
	if settings.Compressatorium.BaseURL == "" {
		return fail("not_configured", nil, "")
	}
	if e.resolve == nil {
		return fail("provider_unavailable", nil, "")
	}
	client, err := e.resolve(ctx)
	if err != nil || client == nil {
		return fail("provider_unavailable", nil, "")
	}
	status, err := client.Test(ctx)
	if err != nil {
		details := status.Details
		if len(details) == 0 {
			details = compressatoriumErrorDetails(compressatoriumErrorKind(err))
		}
		return fail(compressatoriumErrorKind(err), details, status.Version)
	}
	result.OK = true
	result.Version = sanitizeConversionText(status.Version, 64)
	result.Capabilities = status.Capabilities
	if result.Capabilities == nil {
		result.Capabilities = []string{}
	}
	result.Details = status.Details
	if result.Details == nil {
		result.Details = []CompressatoriumCapability{}
	}
	e.persistCompressatoriumTest(ctx, result, result.Capabilities, result.Details)
	if refreshed, err := e.idx.ConversionSettings(ctx); err == nil {
		result.State = compressatoriumState(refreshed)
	}
	return result, nil
}

func compressatoriumErrorDetails(kind string) []CompressatoriumCapability {
	if kind != "invalid_credentials" {
		kind = "provider_unavailable"
	}
	details := []CompressatoriumCapability{}
	for _, t := range []struct{ route, tool, mode string }{
		{"iso-to-zar", "rom_converto", "zar_compress"},
		{"iso-to-xiso-external", "xiso", "xiso_rewrite"},
	} {
		details = append(details, CompressatoriumCapability{
			Route: t.route, Tool: t.tool, Mode: t.mode,
			ReasonKind: kind, Reason: ConversionErrorMessage(kind),
		})
	}
	return details
}

func (e *ConversionEngine) persistCompressatoriumTest(ctx context.Context, result CompressatoriumTestResult, capabilities []string, details []CompressatoriumCapability) {
	last, _ := json.Marshal(map[string]any{
		"ok": result.OK, "error": result.Error, "version": result.Version,
	})
	_, _ = e.idx.db.ExecContext(ctx, `INSERT INTO app_settings(key,value) VALUES(?,?)
	 ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		settingConversionLastTest, string(last))
	if capabilities != nil {
		encoded, _ := json.Marshal(capabilities)
		_, _ = e.idx.db.ExecContext(ctx, `INSERT INTO app_settings(key,value) VALUES(?,?)
		 ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			settingConversionCapabilities, string(encoded))
	}
	if details != nil {
		encoded, _ := json.Marshal(details)
		_, _ = e.idx.db.ExecContext(ctx, `INSERT INTO app_settings(key,value) VALUES(?,?)
		 ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			settingConversionCapabilityDetail, string(encoded))
	}
}

// compressatoriumErrorKind extracts a sanitized kind from an adapter
// error (BatchError kinds are reused as the sanitized vocabulary).
func compressatoriumErrorKind(err error) string {
	kind := batchErrorKind(err)
	switch kind {
	case "auth_failed", "invalid_credentials":
		return "invalid_credentials"
	case "timeout", "provider_unavailable", "compressatorium_unavailable":
		return "provider_unavailable"
	case "malformed_response":
		return kind
	case "unsupported_media":
		return "unsupported_version"
	default:
		return "provider_unavailable"
	}
}

// mappingStatuses validates each path mapping. With probe=true the
// local side must exist as a plain directory under workspace/output
// and accept a create/remove probe file; the library is never
// touched. Remote sanity is rechecked. Without probe only existence
// is reported (summary polling must not write).
func (e *ConversionEngine) mappingStatuses(settings ConversionSettings, probe bool) []CompressatoriumMappingStatus {
	out := []CompressatoriumMappingStatus{}
	for _, m := range settings.Compressatorium.PathMappings {
		status := CompressatoriumMappingStatus{Local: m.Local, Remote: m.Remote, OK: true}
		switch {
		case !e.localMappingAllowed(m.Local):
			status.OK, status.ReasonKind = false, "missing_mapping"
			status.Reason = "local path must be under the workspace or output area, never the library"
		case !path.IsAbs(m.Remote) || m.Remote == "/" || strings.Contains(m.Remote, "//"):
			status.OK, status.ReasonKind = false, "missing_mapping"
			status.Reason = "remote path must be a clean absolute path"
		default:
			info, err := os.Lstat(m.Local)
			if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				status.OK, status.ReasonKind = false, "missing_mapping"
				status.Reason = "local shared directory does not exist"
			} else if probe {
				f, err := os.CreateTemp(m.Local, ".godsend-mapping-probe-*")
				if err != nil {
					status.OK, status.ReasonKind = false, "missing_mapping"
					status.Reason = "local shared directory is not writable"
				} else {
					name := f.Name()
					_ = f.Close()
					_ = os.Remove(name)
				}
			}
		}
		out = append(out, status)
	}
	return out
}

// ValidateCompressatoriumMappings runs the writable-probe mapping test.
func (e *ConversionEngine) ValidateCompressatoriumMappings(ctx context.Context) ([]CompressatoriumMappingStatus, error) {
	settings, err := e.idx.ConversionSettings(ctx)
	if err != nil {
		return nil, err
	}
	return e.mappingStatuses(settings, true), nil
}

// mapLocalToRemote translates a local staging path through the
// longest matching mapping. The local path must sit under a mapped
// workspace/output prefix; anything else (including the library) is
// refused.
func mapLocalToRemote(local string, mappings []CompressatoriumPathMapping) (string, error) {
	local = filepath.Clean(local)
	best := -1
	remote := ""
	for _, m := range mappings {
		if withinDir(local, m.Local) && len(m.Local) > best {
			best = len(m.Local)
			suffix := strings.TrimPrefix(local, filepath.Clean(m.Local))
			remote = path.Join(m.Remote, filepath.ToSlash(suffix))
		}
	}
	if best < 0 {
		return "", ErrConversionCompressatorium
	}
	return remote, nil
}

// mapRemoteToLocal is the inverse translation for result paths.
func mapRemoteToLocal(remote string, mappings []CompressatoriumPathMapping) (string, error) {
	remote = path.Clean("/" + strings.TrimPrefix(remote, "/"))
	best := -1
	local := ""
	for _, m := range mappings {
		prefix := path.Clean(m.Remote)
		if (remote == prefix || strings.HasPrefix(remote, prefix+"/")) && len(prefix) > best {
			best = len(prefix)
			suffix := strings.TrimPrefix(remote, prefix)
			local = filepath.Join(m.Local, filepath.FromSlash(suffix))
		}
	}
	if best < 0 {
		return "", ErrConversionCompressatorium
	}
	return local, nil
}

// externalSource describes a disc image to stage for Compressatorium.
type externalSource struct {
	probe ConversionProbe
	stage func(ctx context.Context, dest string, progress func(done, total int64)) error
}

// convertViaCompressatorium stages the source disc image into the
// workspace (the library is never shared), submits a zar_compress or
// xiso_rewrite job, polls it to completion (cancelling the external
// job on context cancellation) and imports the result file from the
// shared area.
func (e *ConversionEngine) convertViaCompressatorium(
	ctx context.Context, job ConversionJob, item ConversionJobItem, route ConversionRoute,
	source externalSource, workRoot string, settings ConversionSettings,
	progress func(done, total int64),
) (ConversionResult, error) {
	if e.resolve == nil {
		return ConversionResult{}, ErrConversionCompressatorium
	}
	client, err := e.resolve(ctx)
	if err != nil || client == nil {
		return ConversionResult{}, ErrConversionCompressatorium
	}
	mode := "zar_compress"
	if route == RouteISOToXISO {
		mode = "xiso_rewrite"
	}
	probe := source.probe
	stagedName := predictedOutputName(RouteISOToXISO, probe.TitleID, probe.MediaID, probe.Disc, probe.Discs)
	if stagedName == "" {
		stagedName = "input.iso"
	}
	staged := filepath.Join(workRoot, stagedName)
	if err := source.stage(ctx, staged, progress); err != nil {
		return ConversionResult{}, err
	}
	remote, err := mapLocalToRemote(staged, settings.Compressatorium.PathMappings)
	if err != nil {
		return ConversionResult{}, &BatchError{Kind: "missing_mapping"}
	}
	jobID, err := client.Submit(ctx, remote, mode)
	if err != nil {
		return ConversionResult{}, &BatchError{Kind: compressatoriumErrorKind(err)}
	}
	total := item.BytesTotal
	if total <= 0 {
		total = probe.UsedBytes
	}
	for {
		if err := ctx.Err(); err != nil {
			_ = client.Cancel(context.Background(), jobID)
			return ConversionResult{}, err
		}
		state, err := client.Poll(ctx, jobID)
		if err != nil {
			if ctx.Err() != nil {
				_ = client.Cancel(context.Background(), jobID)
				return ConversionResult{}, ctx.Err()
			}
			return ConversionResult{}, &BatchError{Kind: compressatoriumErrorKind(err)}
		}
		switch state.Status {
		case "completed":
			return e.importCompressatoriumResult(ctx, state, route, workRoot, staged, probe, settings)
		case "failed":
			return ConversionResult{}, &BatchError{Kind: "compressatorium_failed"}
		case "cancelled":
			return ConversionResult{}, convErr(ConvErrCancelled, "compressatorium job cancelled")
		default:
			if progress != nil && total > 0 && state.Progress >= 0 {
				progress(total*int64(min(state.Progress, 95))/100, total)
			}
		}
		select {
		case <-ctx.Done():
			_ = client.Cancel(context.Background(), jobID)
			return ConversionResult{}, ctx.Err()
		case <-time.After(e.opts.PollInterval):
		}
	}
}

// stageSourceISO copies the catalog ISO into the workspace through
// the rooted library API.
func (e *ConversionEngine) stageSourceISO(ctx context.Context, catalog Item, staged string, progress func(done, total int64)) error {
	root, err := e.libraryRoot(ctx)
	if err != nil {
		return err
	}
	defer root.Close()
	if _, err := libraryAbs(root, e.idx.root, catalog.Path); err != nil {
		return err
	}
	in, err := root.Open(catalog.Path)
	if err != nil {
		return ErrConversionSourceUnavailable
	}
	defer in.Close()
	out, err := os.OpenFile(staged, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return ErrConversionWorkspaceUnavailable
	}
	var written int64
	buf := make([]byte, 256<<10)
	for {
		if err := ctx.Err(); err != nil {
			out.Close()
			return err
		}
		n, readErr := in.Read(buf)
		if n > 0 {
			if _, err := out.Write(buf[:n]); err != nil {
				out.Close()
				return ErrConversionWorkspaceUnavailable
			}
			written += int64(n)
			if progress != nil && catalog.Size > 0 {
				progress(min(written, catalog.Size)/2, catalog.Size)
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			out.Close()
			return convWrap(ConvErrIO, readErr, "read source ISO")
		}
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return ErrConversionWorkspaceUnavailable
	}
	return out.Close()
}

// importCompressatoriumResult locates the produced file in the
// shared area, hashes it and moves it into the workspace temp dir so
// the normal publish path can place it in the output inventory.
func (e *ConversionEngine) importCompressatoriumResult(
	ctx context.Context, state CompressatoriumJobState, route ConversionRoute,
	workRoot, staged string, probe ConversionProbe, settings ConversionSettings,
) (ConversionResult, error) {
	ext := ".zar"
	format := FormatZAR
	if route == RouteISOToXISO {
		ext, format = ".iso", FormatXISOTrimmed
	}
	var local string
	if state.OutputPath != "" {
		mapped, err := mapRemoteToLocal(state.OutputPath, settings.Compressatorium.PathMappings)
		if err != nil {
			return ConversionResult{}, ErrConversionCompressatorium
		}
		local = mapped
	} else {
		entries, err := os.ReadDir(workRoot)
		if err != nil {
			return ConversionResult{}, ErrConversionCompressatorium
		}
		for _, entry := range entries {
			if entry.Type().IsRegular() && strings.EqualFold(filepath.Ext(entry.Name()), ext) &&
				filepath.Join(workRoot, entry.Name()) != staged {
				local = filepath.Join(workRoot, entry.Name())
				break
			}
		}
		if local == "" {
			return ConversionResult{}, ErrConversionCompressatorium
		}
	}
	if !withinDir(local, e.opts.WorkspaceDir) && !withinDir(local, e.opts.OutputDir) {
		return ConversionResult{}, ErrConversionCompressatorium
	}
	info, err := os.Lstat(local)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return ConversionResult{}, ErrConversionCompressatorium
	}
	sha, size, err := hashFileSHA256(local)
	if err != nil {
		return ConversionResult{}, convWrap(ConvErrIO, err, "hash compressatorium result")
	}
	name := predictedOutputName(route, probe.TitleID, probe.MediaID, probe.Disc, probe.Discs)
	if name == "" {
		name = "output" + ext
	}
	dest := filepath.Join(workRoot, name)
	if filepath.Clean(local) != filepath.Clean(dest) {
		if _, _, err := copyFileExclusive(ctx, local, dest, size); err != nil {
			// Destination may be the staged input name (xiso rewrite
			// in place); replace the staged copy, never user data:
			// dest is inside our per-item workRoot.
			if dest == staged {
				_ = os.Remove(staged)
				if _, _, err := copyFileExclusive(ctx, local, dest, size); err != nil {
					return ConversionResult{}, err
				}
			} else {
				return ConversionResult{}, err
			}
		}
	}
	if filepath.Clean(staged) != filepath.Clean(dest) {
		_ = os.Remove(staged)
	}
	note := fmt.Sprintf(
		"ZAR produced by the external Compressatorium service; structural verification is not available for ZAR, SHA-256 recorded (%s).",
		sha[:12])
	if route == RouteISOToXISO {
		note = "Trimmed XISO produced by the external Compressatorium service (xiso_rewrite)."
	}
	return ConversionResult{
		Route: route, Format: format,
		OutputPath: name, Paths: []string{name},
		SizeBytes: size, SHA256: sha, SHA256Kind: "file",
		TitleID: probe.TitleID, MediaID: probe.MediaID,
		Disc: probe.Disc, Discs: probe.Discs, FileCount: 1,
		Notes: []string{note},
	}, nil
}
