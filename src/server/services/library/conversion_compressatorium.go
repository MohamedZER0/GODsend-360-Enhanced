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

// CompressatoriumStatus is the result of a connection test.
type CompressatoriumStatus struct {
	Version      string
	Capabilities []string // route ids: "iso-to-zar", "iso-to-xiso-external"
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
	OK           bool
	Version      string
	Capabilities []string
	Error        string
}

// TestCompressatorium probes the configured service (even while the
// provider is disabled, so operators can validate before enabling),
// persists capabilities/last-test state, and never returns the token
// or raw provider errors.
func (e *ConversionEngine) TestCompressatorium(ctx context.Context) (CompressatoriumTestResult, error) {
	settings, err := e.idx.ConversionSettings(ctx)
	if err != nil {
		return CompressatoriumTestResult{}, err
	}
	result := CompressatoriumTestResult{Capabilities: []string{}}
	fail := func(kind string) (CompressatoriumTestResult, error) {
		result.Error = kind
		e.persistCompressatoriumTest(ctx, result, nil)
		return result, nil
	}
	if settings.Compressatorium.BaseURL == "" {
		return fail("not_configured")
	}
	if e.resolve == nil {
		return fail("compressatorium_unavailable")
	}
	client, err := e.resolve(ctx)
	if err != nil || client == nil {
		return fail("compressatorium_unavailable")
	}
	status, err := client.Test(ctx)
	if err != nil {
		return fail(compressatoriumErrorKind(err))
	}
	result.OK = true
	result.Version = sanitizeConversionText(status.Version, 64)
	result.Capabilities = status.Capabilities
	if result.Capabilities == nil {
		result.Capabilities = []string{}
	}
	e.persistCompressatoriumTest(ctx, result, result.Capabilities)
	return result, nil
}

func (e *ConversionEngine) persistCompressatoriumTest(ctx context.Context, result CompressatoriumTestResult, capabilities []string) {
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
}

// compressatoriumErrorKind extracts a sanitized kind from an adapter
// error (BatchError kinds are reused as the sanitized vocabulary).
func compressatoriumErrorKind(err error) string {
	kind := batchErrorKind(err)
	switch kind {
	case "auth_failed", "timeout", "malformed_response", "provider_unavailable", "unsupported_media":
		return kind
	default:
		return "compressatorium_unavailable"
	}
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

// convertViaCompressatorium stages the source ISO into the workspace
// (the library is never shared), submits a zar_compress job, polls it
// to completion and imports the result file from the shared area.
func (e *ConversionEngine) convertViaCompressatorium(
	ctx context.Context, job ConversionJob, item ConversionJobItem, catalog Item,
	workRoot string, settings ConversionSettings, progress func(done, total int64),
) (ConversionResult, error) {
	if e.resolve == nil {
		return ConversionResult{}, ErrConversionCompressatorium
	}
	client, err := e.resolve(ctx)
	if err != nil || client == nil {
		return ConversionResult{}, ErrConversionCompressatorium
	}
	// Probe first for identity and to refuse non-disc sources early.
	probe, err := e.probeItem(ctx, catalog)
	if err != nil {
		return ConversionResult{}, err
	}
	stagedName := predictedOutputName(RouteISOToXISO, probe.TitleID, probe.MediaID, probe.Disc, probe.Discs)
	if stagedName == "" {
		stagedName = "input.iso"
	}
	staged := filepath.Join(workRoot, stagedName)
	if err := e.stageSourceISO(ctx, catalog, staged, progress); err != nil {
		return ConversionResult{}, err
	}
	remote, err := mapLocalToRemote(staged, settings.Compressatorium.PathMappings)
	if err != nil {
		return ConversionResult{}, err
	}
	jobID, err := client.Submit(ctx, remote, "zar_compress")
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
			return e.importCompressatoriumResult(ctx, state, workRoot, staged, probe, settings)
		case "failed":
			return ConversionResult{}, &BatchError{Kind: "compressatorium_failed"}
		case "cancelled":
			return ConversionResult{}, convErr(ConvErrCancelled, "compressatorium job cancelled")
		default:
			if progress != nil && total > 0 && state.Progress >= 0 {
				progress(total*int64(min(state.Progress, 100))/100, total)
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

// importCompressatoriumResult locates the produced ZAR file in the
// shared area, hashes it and moves it into the workspace temp dir so
// the normal publish path can place it in the output inventory.
func (e *ConversionEngine) importCompressatoriumResult(
	ctx context.Context, state CompressatoriumJobState, workRoot, staged string,
	probe ConversionProbe, settings ConversionSettings,
) (ConversionResult, error) {
	var local string
	if state.OutputPath != "" {
		mapped, err := mapRemoteToLocal(state.OutputPath, settings.Compressatorium.PathMappings)
		if err != nil {
			return ConversionResult{}, ErrConversionCompressatorium
		}
		local = mapped
	} else {
		// Fallback: a .zar file next to the staged input.
		entries, err := os.ReadDir(workRoot)
		if err != nil {
			return ConversionResult{}, ErrConversionCompressatorium
		}
		for _, entry := range entries {
			if entry.Type().IsRegular() && strings.EqualFold(filepath.Ext(entry.Name()), ".zar") {
				local = filepath.Join(workRoot, entry.Name())
				break
			}
		}
		if local == "" {
			return ConversionResult{}, ErrConversionCompressatorium
		}
	}
	// The result must live under the workspace or output area and be a
	// plain file; every component below that root is checked.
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
	name := predictedOutputName(RouteISOToZAR, probe.TitleID, probe.MediaID, probe.Disc, probe.Discs)
	if name == "" {
		name = "output.zar"
	}
	dest := filepath.Join(workRoot, name)
	if filepath.Clean(local) != filepath.Clean(dest) {
		// Copy (never move) so a result the service still owns in a
		// shared output directory is left untouched.
		if _, _, err := copyFileExclusive(ctx, local, dest, size); err != nil {
			return ConversionResult{}, err
		}
	}
	// Remove the staged input so only the result is published.
	_ = os.Remove(staged)
	return ConversionResult{
		Route: RouteISOToZAR, Format: FormatZAR,
		OutputPath: name, Paths: []string{name},
		SizeBytes: size, SHA256: sha, SHA256Kind: "file",
		TitleID: probe.TitleID, MediaID: probe.MediaID,
		Disc: probe.Disc, Discs: probe.Discs, FileCount: 1,
		Notes: []string{fmt.Sprintf(
			"ZAR produced by the external Compressatorium service; structural verification is not available for ZAR, SHA-256 recorded (%s).",
			sha[:12])},
	}, nil
}
