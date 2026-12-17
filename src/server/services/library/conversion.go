package library

// Phase 5C Conversion Workshop (schema 7): persistent conversion jobs
// over the native conversion core, an outputs inventory, original-ISO
// import from /downloads/imports, and the optional external
// Compressatorium provider for ZAR output.
//
// Sources are read from the read-only library through rooted file APIs;
// conversion work happens in a workspace area and results are moved to
// a separate output area, never overwriting existing files. Nothing
// here writes to the library or a console, installs or activates
// anything, or alters signatures/licensing/DRM. Reconstructed ISOs are
// labelled as such everywhere; imported originals are kept distinct.
//
// Internet Archive acquisition of original ISOs is deliberately not
// implemented here: the existing allowlist pattern authorizes title
// updates only, so originals enter through the operator-managed
// imports folder until a separate authorization design exists.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

var (
	ErrConversionBusy                 = errors.New("library: a conversion job is already active")
	ErrConversionInvalid              = errors.New("library: invalid conversion request")
	ErrConversionInvalidRoute         = errors.New("library: unknown conversion route")
	ErrConversionRouteUnavailable     = errors.New("library: conversion route is unavailable")
	ErrConversionTransition           = errors.New("library: conversion job cannot do that now")
	ErrConversionSourceUnavailable    = errors.New("library: source package is unavailable")
	ErrConversionWorkspaceUnavailable = errors.New("library: conversion workspace unavailable")
	ErrConversionOutputUnavailable    = errors.New("library: conversion output area unavailable")
	ErrConversionDownloadsUnavailable = errors.New("library: downloads area unavailable")
	ErrConversionInsufficientSpace    = errors.New("library: insufficient space for conversion")
	ErrConversionCompressatorium      = errors.New("library: compressatorium unavailable")
	ErrConversionInvalidSettings      = errors.New("library: invalid conversion settings")
	ErrConversionInvalidImport        = errors.New("library: invalid import file")
)

// ConversionSettings are the persisted operator settings. CPU/memory
// limits are soft: they cap effective concurrency (see
// EffectiveConcurrency) and are documented as such; no cgroup
// enforcement is faked. The Compressatorium token lives in
// provider_config (name "compressatorium") and is never returned by
// the API; CompressatoriumToken here is write-only input (empty keeps
// the saved token).
type ConversionSettings struct {
	Concurrency      int     // 1..4, default 1
	CPULimit         float64 // cores, 0 = no explicit limit
	MemoryLimitMB    int     // 0 = no explicit limit
	AutoVerify       bool
	Compressatorium  CompressatoriumSettings
	LastTestOK       bool
	LastTestError    string
	LastTestVersion  string
	Capabilities     []string
	HasToken         bool
	compressToken    string // internal: resolved secret, never serialized
	compressTokenSet bool
}

// CompressatoriumSettings is the operator configuration for the
// optional external Compressatorium service (disabled by default).
type CompressatoriumSettings struct {
	Enabled      bool
	BaseURL      string
	PathMappings []CompressatoriumPathMapping
}

// CompressatoriumPathMapping translates a shared directory between
// this server's view (Local, under the workspace or output area only,
// never the library) and Compressatorium's view (Remote).
type CompressatoriumPathMapping struct {
	Local  string
	Remote string
}

func DefaultConversionSettings() ConversionSettings {
	return ConversionSettings{
		Concurrency: 1, AutoVerify: true,
		Capabilities: []string{},
		Compressatorium: CompressatoriumSettings{
			PathMappings: []CompressatoriumPathMapping{},
		},
	}
}

// EffectiveConcurrency applies the stored soft limits honestly: the
// configured concurrency, capped at 4 and, when a CPU limit is set, at
// ceil(cpuLimit) parallel conversions.
func (s ConversionSettings) EffectiveConcurrency() int {
	n := s.Concurrency
	if n < 1 {
		n = 1
	}
	if n > 4 {
		n = 4
	}
	if s.CPULimit > 0 {
		if cap := int(math.Ceil(s.CPULimit)); cap >= 1 && cap < n {
			n = cap
		}
	}
	return n
}

const (
	settingConversionConcurrency  = "conversion_concurrency"
	settingConversionCPULimit     = "conversion_cpu_limit"
	settingConversionMemoryLimit  = "conversion_memory_limit_mb"
	settingConversionAutoVerify   = "conversion_auto_verify"
	settingConversionPathMappings = "conversion_compressatorium_path_mappings"
	settingConversionCapabilities = "conversion_compressatorium_capabilities"
	settingConversionLastTest     = "conversion_compressatorium_last_test"
	compressatoriumProviderName   = "compressatorium"
)

// ConversionSettings reads persisted settings, applying defaults.
func (i *Index) ConversionSettings(ctx context.Context) (ConversionSettings, error) {
	s := DefaultConversionSettings()
	get := func(key string) (string, bool) {
		v, ok, err := i.getSetting(ctx, key)
		if err != nil {
			return "", false
		}
		return v, ok
	}
	if v, ok := get(settingConversionConcurrency); ok {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 4 {
			s.Concurrency = n
		}
	}
	if v, ok := get(settingConversionCPULimit); ok {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 && f <= 64 {
			s.CPULimit = f
		}
	}
	if v, ok := get(settingConversionMemoryLimit); ok {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n <= 1<<20 {
			s.MemoryLimitMB = n
		}
	}
	if v, ok := get(settingConversionAutoVerify); ok {
		s.AutoVerify = v == "1"
	}
	if v, ok := get(settingConversionPathMappings); ok {
		var mappings []CompressatoriumPathMapping
		if json.Unmarshal([]byte(v), &mappings) == nil && mappings != nil {
			s.Compressatorium.PathMappings = mappings
		}
	}
	if v, ok := get(settingConversionCapabilities); ok {
		var caps []string
		if json.Unmarshal([]byte(v), &caps) == nil && caps != nil {
			s.Capabilities = caps
		}
	}
	if v, ok := get(settingConversionLastTest); ok {
		var last struct {
			OK      bool   `json:"ok"`
			Error   string `json:"error"`
			Version string `json:"version"`
		}
		if json.Unmarshal([]byte(v), &last) == nil {
			s.LastTestOK, s.LastTestError, s.LastTestVersion = last.OK, last.Error, last.Version
		}
	}
	cfg, _, err := i.ProviderConfig(ctx, compressatoriumProviderName)
	if err != nil {
		return s, err
	}
	s.Compressatorium.Enabled = cfg.Enabled
	s.Compressatorium.BaseURL = cfg.BaseURL
	s.HasToken = cfg.Secret != ""
	s.compressToken = cfg.Secret
	return s, nil
}

// SetConversionSettings validates and persists settings. A non-empty
// token replaces the saved one; empty keeps it (write-only field).
// Concurrency is clamped to the supported 1..4 range.
func (e *ConversionEngine) SetConversionSettings(ctx context.Context, s ConversionSettings, token string) (ConversionSettings, error) {
	if s.Concurrency < 1 {
		s.Concurrency = 1
	}
	if s.Concurrency > 4 {
		s.Concurrency = 4
	}
	if s.CPULimit < 0 || s.CPULimit > 64 || math.IsNaN(s.CPULimit) || math.IsInf(s.CPULimit, 0) ||
		s.MemoryLimitMB < 0 || s.MemoryLimitMB > 1<<20 {
		return ConversionSettings{}, ErrConversionInvalidSettings
	}
	baseURL := strings.TrimSuffix(strings.TrimSpace(s.Compressatorium.BaseURL), "/")
	if baseURL != "" {
		if err := ValidateCompressatoriumBaseURL(baseURL); err != nil {
			return ConversionSettings{}, ErrConversionInvalidSettings
		}
	}
	if len(token) > 1024 || strings.ContainsAny(token, " \t\r\n\x00") {
		return ConversionSettings{}, ErrConversionInvalidSettings
	}
	mappings, err := e.validatePathMappings(s.Compressatorium.PathMappings)
	if err != nil {
		return ConversionSettings{}, err
	}
	current, err := e.idx.ConversionSettings(ctx)
	if err != nil {
		return ConversionSettings{}, err
	}
	secret := current.compressToken
	if token != "" {
		secret = token
	}
	if err := e.idx.SetProviderConfig(ctx, ProviderConfig{
		Name: compressatoriumProviderName, Enabled: s.Compressatorium.Enabled,
		BaseURL: baseURL, Secret: secret,
	}); err != nil {
		return ConversionSettings{}, ErrConversionInvalidSettings
	}
	mappingsJSON, err := json.Marshal(mappings)
	if err != nil {
		return ConversionSettings{}, err
	}
	autoVerify := "0"
	if s.AutoVerify {
		autoVerify = "1"
	}
	tx, err := e.idx.db.BeginTx(ctx, nil)
	if err != nil {
		return ConversionSettings{}, err
	}
	defer tx.Rollback()
	for key, value := range map[string]string{
		settingConversionConcurrency:  strconv.Itoa(s.Concurrency),
		settingConversionCPULimit:     strconv.FormatFloat(s.CPULimit, 'f', -1, 64),
		settingConversionMemoryLimit:  strconv.Itoa(s.MemoryLimitMB),
		settingConversionAutoVerify:   autoVerify,
		settingConversionPathMappings: string(mappingsJSON),
	} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO app_settings(key,value) VALUES(?,?)
		 ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value); err != nil {
			return ConversionSettings{}, err
		}
	}
	if current.Compressatorium.BaseURL != baseURL {
		// A different service must re-prove its capabilities.
		for _, key := range []string{settingConversionCapabilities, settingConversionLastTest} {
			if _, err := tx.ExecContext(ctx, "DELETE FROM app_settings WHERE key=?", key); err != nil {
				return ConversionSettings{}, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return ConversionSettings{}, err
	}
	return e.idx.ConversionSettings(ctx)
}

// ValidateCompressatoriumBaseURL accepts an operator-configured
// http(s) origin (optionally with a path prefix) with no credentials,
// query or fragment. Private/LAN hosts are allowed because the
// operator configured them explicitly; link-local/metadata addresses
// are rejected at dial time by the client.
func ValidateCompressatoriumBaseURL(raw string) error {
	if len(raw) > 512 {
		return ErrConversionInvalidSettings
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return ErrConversionInvalidSettings
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return ErrConversionInvalidSettings
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return ErrConversionInvalidSettings
		}
	}
	return nil
}

// validatePathMappings enforces the shared-volume safety rules: the
// local side must sit under the workspace or output area (the
// container paths /workspace and /output, or the configured dirs),
// never under the library or downloads; both sides are clean absolute
// paths without traversal.
func (e *ConversionEngine) validatePathMappings(mappings []CompressatoriumPathMapping) ([]CompressatoriumPathMapping, error) {
	if len(mappings) > 16 {
		return nil, ErrConversionInvalidSettings
	}
	out := []CompressatoriumPathMapping{}
	seen := map[string]bool{}
	for _, m := range mappings {
		local := filepath.Clean(strings.TrimSpace(m.Local))
		remote := path.Clean(strings.TrimSpace(strings.ReplaceAll(m.Remote, "\\", "/")))
		if !filepath.IsAbs(local) || len(local) > 512 || !path.IsAbs(remote) || len(remote) > 512 ||
			strings.Contains(local, "\x00") || strings.Contains(remote, "\x00") {
			return nil, ErrConversionInvalidSettings
		}
		if !e.localMappingAllowed(local) {
			return nil, ErrConversionInvalidSettings
		}
		if seen[local] {
			return nil, ErrConversionInvalidSettings
		}
		seen[local] = true
		out = append(out, CompressatoriumPathMapping{Local: local, Remote: remote})
	}
	return out, nil
}

func (e *ConversionEngine) localMappingAllowed(local string) bool {
	for _, forbidden := range []string{e.idx.root, "/library", e.opts.DownloadsDir, "/downloads"} {
		if forbidden != "" && withinDir(local, forbidden) {
			return false
		}
	}
	for _, allowed := range []string{e.opts.WorkspaceDir, e.opts.OutputDir, "/workspace", "/output"} {
		if allowed != "" && withinDir(local, allowed) {
			return true
		}
	}
	return false
}

// withinDir reports whether p equals dir or sits beneath it. Both are
// expected clean absolute paths.
func withinDir(p, dir string) bool {
	dir = filepath.Clean(dir)
	return p == dir || strings.HasPrefix(p, dir+string(filepath.Separator))
}

// ---- Records ---------------------------------------------------------------

// ConversionJob is one persistent conversion job with progress.
type ConversionJob struct {
	ID          int64
	Kind        string // always "conversion"
	Route       string
	Status      string // running, paused, interrupted, completed, failed, cancelled
	Verify      bool
	Total       int
	Queued      int // pending items
	Running     int
	Completed   int
	Failed      int
	Skipped     int
	BytesDone   int64
	BytesTotal  int64
	SpeedBPS    int64
	Percent     int   // 0-100, -1 indeterminate
	EtaSeconds  int64 // -1 unknown
	CurrentName string
	CreatedMS   int64
	StartedMS   int64
	FinishedMS  int64
	Error       string
}

// ConversionJobItem is one source package in a job, with provenance.
type ConversionJobItem struct {
	ID           int64
	JobID        int64
	PackageID    int64
	Route        string
	Status       string // pending, running, completed, failed, skipped
	Name         string
	TitleID      string
	MediaID      string
	Disc         int
	Discs        int
	Edition      string
	SourceName   string
	SourceKind   string
	BytesDone    int64
	BytesTotal   int64
	SpeedBPS     int64
	OutputName   string
	OutputSize   int64
	OutputFormat string
	SHA256       string
	ErrorKind    string
	ErrorMessage string
	Notes        string
	Attempts     int
	UpdatedMS    int64
}

// ConversionOutput is one inventoried file/folder in the output area.
// Name is slash-separated relative to the output root.
type ConversionOutput struct {
	ID              int64
	Name            string
	Format          string
	Route           string
	TitleID         string
	MediaID         string
	Disc            int
	Discs           int
	Size            int64
	SHA256          string
	SourcePackageID int64
	SourceName      string
	Verified        bool
	CreatedMS       int64
}

// ConversionSourceInfo is one convertible catalog package.
type ConversionSourceInfo struct {
	PackageID int64
	TitleID   string
	MediaID   string
	Name      string
	Kind      string // god, iso, xex
	Format    string // god, iso-original, xex-extracted
	Disc      int
	Discs     int
	Edition   string
	Size      int64
	Routes    []string
}

// ConversionPlanItem is one planned conversion. Conflict is empty when
// the item can proceed; otherwise it explains the blocking problem
// (output already exists, duplicate in plan, route cannot convert
// this source kind).
type ConversionPlanItem struct {
	PackageID      int64
	Name           string
	TitleID        string
	MediaID        string
	Disc           int
	Discs          int
	Route          string
	EstimatedBytes int64
	OutputName     string
	Conflict       string
}

// ConversionPlan is a dry-run preview; planning writes nothing.
type ConversionPlan struct {
	Items               []ConversionPlanItem
	TotalEstimatedBytes int64
	Destination         string
	Warnings            []string
}

// ConversionImport is one operator-placed ISO in /downloads/imports.
type ConversionImport struct {
	Name           string
	Size           int64
	DetectedFormat string
	TitleID        string
	MediaID        string
	Disc           int
	Matched        bool
}

// ConversionSummary aggregates storage, routes, settings and stats.
type ConversionSummary struct {
	WorkspaceAvailable bool
	OutputAvailable    bool
	DownloadsAvailable bool
	WorkspaceFreeBytes int64
	OutputFreeBytes    int64
	Routes             []ConversionRouteInfo
	Settings           ConversionSettings
	Stats              ConversionStats
}

type ConversionStats struct {
	Queued      int
	Running     int
	Completed   int
	Failed      int
	Outputs     int
	OutputBytes int64
}

const conversionJobColumns = `j.id,j.kind,j.route,j.status,j.verify,j.total,j.created_ms,j.started_ms,j.finished_ms,j.error,
 coalesce(sum(i.status='pending'),0),coalesce(sum(i.status='running'),0),
 coalesce(sum(i.status='completed'),0),coalesce(sum(i.status='failed'),0),
 coalesce(sum(i.status='skipped'),0),coalesce(sum(i.bytes_done),0),
 coalesce(sum(i.bytes_total),0),
 coalesce(sum(CASE WHEN i.status='running' THEN i.speed_bps ELSE 0 END),0),
 coalesce((SELECT name FROM conversion_job_items r WHERE r.job_id=j.id AND r.status='running' ORDER BY r.id LIMIT 1),'')`

const conversionJobFrom = ` FROM conversion_jobs j LEFT JOIN conversion_job_items i ON i.job_id=j.id `

func scanConversionJob(row interface{ Scan(...any) error }) (ConversionJob, error) {
	var j ConversionJob
	var verify bool
	err := row.Scan(&j.ID, &j.Kind, &j.Route, &j.Status, &verify, &j.Total,
		&j.CreatedMS, &j.StartedMS, &j.FinishedMS, &j.Error,
		&j.Queued, &j.Running, &j.Completed, &j.Failed, &j.Skipped,
		&j.BytesDone, &j.BytesTotal, &j.SpeedBPS, &j.CurrentName)
	j.Verify = verify
	if err == nil {
		j.Percent, j.EtaSeconds = conversionJobProgress(j)
	}
	return j, err
}

func conversionJobProgress(j ConversionJob) (int, int64) {
	remaining := j.Queued + j.Running
	eta := int64(-1)
	if remaining == 0 {
		eta = 0
	} else if j.SpeedBPS > 0 && j.BytesTotal > j.BytesDone {
		eta = (j.BytesTotal - j.BytesDone + j.SpeedBPS - 1) / j.SpeedBPS
	}
	switch {
	case j.Status == "completed" && remaining == 0:
		return 100, eta
	case j.BytesTotal == 0 && remaining > 0:
		return -1, eta
	case j.BytesTotal == 0:
		return 100, eta
	default:
		percent := int(j.BytesDone * 100 / j.BytesTotal)
		return min(max(percent, 0), 100), eta
	}
}

func (i *Index) conversionJob(ctx context.Context, id int64) (ConversionJob, error) {
	return scanConversionJob(i.db.QueryRowContext(ctx,
		"SELECT "+conversionJobColumns+conversionJobFrom+"WHERE j.id=? GROUP BY j.id", id))
}

func (e *ConversionEngine) Job(ctx context.Context, id int64) (ConversionJob, error) {
	return e.idx.conversionJob(ctx, id)
}

func (e *ConversionEngine) Jobs(ctx context.Context, limit int) ([]ConversionJob, error) {
	if limit < 1 || limit > 100 {
		limit = 50
	}
	rows, err := e.idx.db.QueryContext(ctx,
		"SELECT "+conversionJobColumns+conversionJobFrom+"GROUP BY j.id ORDER BY j.id DESC LIMIT ?", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ConversionJob{}
	for rows.Next() {
		job, err := scanConversionJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, job)
	}
	return out, rows.Err()
}

func (e *ConversionEngine) JobItems(ctx context.Context, jobID int64) ([]ConversionJobItem, error) {
	if _, err := e.idx.conversionJob(ctx, jobID); err != nil {
		return nil, err
	}
	rows, err := e.idx.db.QueryContext(ctx, `SELECT id,job_id,package_id,route,status,name,title_id,media_id,
	 disc,discs,edition,source_name,source_kind,bytes_done,bytes_total,speed_bps,output_name,output_size,
	 output_format,sha256,error_kind,error_message,notes,attempts,updated_ms
	 FROM conversion_job_items WHERE job_id=? ORDER BY id`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ConversionJobItem{}
	for rows.Next() {
		var item ConversionJobItem
		if err := rows.Scan(&item.ID, &item.JobID, &item.PackageID, &item.Route, &item.Status,
			&item.Name, &item.TitleID, &item.MediaID, &item.Disc, &item.Discs, &item.Edition,
			&item.SourceName, &item.SourceKind, &item.BytesDone, &item.BytesTotal, &item.SpeedBPS,
			&item.OutputName, &item.OutputSize, &item.OutputFormat, &item.SHA256,
			&item.ErrorKind, &item.ErrorMessage, &item.Notes, &item.Attempts, &item.UpdatedMS); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// Outputs lists the inventoried output area contents, newest first.
func (e *ConversionEngine) Outputs(ctx context.Context, limit int) ([]ConversionOutput, error) {
	if limit < 1 || limit > 1000 {
		limit = 500
	}
	return e.queryOutputs(ctx, "", nil, limit)
}

func (e *ConversionEngine) queryOutputs(ctx context.Context, where string, args []any, limit int) ([]ConversionOutput, error) {
	rows, err := e.idx.db.QueryContext(ctx, `SELECT id,name,format,route,title_id,media_id,disc,discs,size,
	 sha256,source_package_id,source_name,verified,created_ms FROM conversion_outputs `+where+
		` ORDER BY created_ms DESC,id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ConversionOutput{}
	for rows.Next() {
		var o ConversionOutput
		if err := rows.Scan(&o.ID, &o.Name, &o.Format, &o.Route, &o.TitleID, &o.MediaID,
			&o.Disc, &o.Discs, &o.Size, &o.SHA256, &o.SourcePackageID, &o.SourceName,
			&o.Verified, &o.CreatedMS); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

func (e *ConversionEngine) recordOutput(ctx context.Context, o ConversionOutput) (ConversionOutput, error) {
	if o.CreatedMS == 0 {
		o.CreatedMS = tuNowMS()
	}
	res, err := e.idx.db.ExecContext(ctx, `INSERT INTO conversion_outputs
	 (name,format,route,title_id,media_id,disc,discs,size,sha256,source_package_id,source_name,verified,created_ms)
	 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		o.Name, o.Format, o.Route, o.TitleID, o.MediaID, o.Disc, o.Discs, o.Size, o.SHA256,
		o.SourcePackageID, o.SourceName, o.Verified, o.CreatedMS)
	if err != nil {
		return o, err
	}
	o.ID, _ = res.LastInsertId()
	return o, nil
}

// ConversionErrorMessage maps a stored error kind to a sanitized
// human-readable string. Empty kind means no error.
func ConversionErrorMessage(kind string) string {
	switch kind {
	case "":
		return ""
	case string(ConvErrUnsupportedSource):
		return "The source package format is not supported for conversion."
	case string(ConvErrCorruptSource):
		return "The source package appears to be corrupt."
	case string(ConvErrIncompleteSource):
		return "The source package is incomplete."
	case string(ConvErrUnsupportedRoute):
		return "That conversion route is not available for this source."
	case string(ConvErrIO):
		return "A storage error occurred during conversion."
	case string(ConvErrCancelled):
		return "The conversion was cancelled."
	case string(ConvErrOutputInvalid):
		return "The converted output failed verification."
	case "insufficient_space":
		return "There is not enough free space in the workspace or output area."
	case "workspace_unavailable":
		return "The conversion workspace is unavailable."
	case "output_unavailable":
		return "The conversion output area is unavailable."
	case "source_unavailable":
		return "The source package is no longer available in the catalog."
	case "source_changed":
		return "The source package changed since the last scan."
	case "output_conflict":
		return "An output with this name already exists and was not overwritten."
	case "compressatorium_unavailable":
		return "The external Compressatorium service is unavailable."
	case "compressatorium_failed":
		return "Compressatorium reported that the job failed."
	case "interrupted":
		return "The job was interrupted and can be resumed."
	case "items_failed":
		return "All items in this job failed."
	default:
		return "The conversion failed. Try again later."
	}
}

// sanitizeConversionText strips anything path- or secret-like from a
// message before persistence: only short printable text survives.
func sanitizeConversionText(s string, max int) string {
	s = cleanField(s, max)
	for _, marker := range []string{"/library", "/workspace", "/output", "/downloads", "/data"} {
		s = strings.ReplaceAll(s, marker, "…")
	}
	return s
}

// routeAvailableNow reports registry availability adjusted for the
// Compressatorium-backed ZAR route.
func routeAvailableNow(info ConversionRouteInfo, settings ConversionSettings) (bool, string) {
	if info.Route == RouteISOToZAR {
		if settings.Compressatorium.Enabled && slices.Contains(settings.Capabilities, "iso-to-zar") {
			if len(settings.Compressatorium.PathMappings) == 0 {
				return false, "Configure Compressatorium shared-directory path mappings first."
			}
			return true, ""
		}
		if !settings.Compressatorium.Enabled {
			return false, "ZAR requires the external Compressatorium service (disabled)."
		}
		return false, "Compressatorium has not reported ZAR capability; run a connection test."
	}
	return info.Available, info.UnavailableReason
}

// Summary aggregates storage availability, routes, settings and stats.
func (e *ConversionEngine) Summary(ctx context.Context) (ConversionSummary, error) {
	settings, err := e.idx.ConversionSettings(ctx)
	if err != nil {
		return ConversionSummary{}, err
	}
	workspaceOK, workspaceFree, _ := e.dirStatus(e.opts.WorkspaceDir)
	outputOK, outputFree, _ := e.dirStatus(e.opts.OutputDir)
	downloadsOK, _, _ := e.dirStatus(e.opts.DownloadsDir)
	routes := ConversionRoutes()
	for n := range routes {
		routes[n].Available, routes[n].UnavailableReason = routeAvailableNow(routes[n], settings)
	}
	summary := ConversionSummary{
		WorkspaceAvailable: workspaceOK, OutputAvailable: outputOK,
		DownloadsAvailable: downloadsOK,
		WorkspaceFreeBytes: workspaceFree, OutputFreeBytes: outputFree,
		Routes: routes, Settings: settings,
	}
	err = e.idx.db.QueryRowContext(ctx, `SELECT
	 coalesce(sum(status='pending'),0),coalesce(sum(status='running'),0),
	 coalesce(sum(status='completed'),0),coalesce(sum(status='failed'),0)
	 FROM conversion_job_items`).Scan(&summary.Stats.Queued, &summary.Stats.Running,
		&summary.Stats.Completed, &summary.Stats.Failed)
	if err != nil {
		return summary, err
	}
	err = e.idx.db.QueryRowContext(ctx,
		"SELECT count(*),coalesce(sum(size),0) FROM conversion_outputs").
		Scan(&summary.Stats.Outputs, &summary.Stats.OutputBytes)
	return summary, err
}

// sourceFormat maps a catalog kind to the format taxonomy.
func sourceFormat(kind string) string {
	switch kind {
	case "god":
		return string(FormatGOD)
	case "iso":
		return string(FormatISOOriginal)
	case "xex":
		return string(FormatXEXExtracted)
	}
	return kind
}

func routesForKind(kind string) []string {
	out := []string{}
	for _, r := range ConversionRoutes() {
		if r.SourceKind == kind {
			out = append(out, string(r.Route))
		}
	}
	return out
}

// visibleConversionItems returns present, visible god/iso/xex packages.
func (e *ConversionEngine) visibleConversionItems(ctx context.Context) ([]Item, error) {
	rows, err := e.idx.db.QueryContext(ctx, visible+
		"SELECT body FROM packages WHERE missing=0 AND kind IN ('god','iso','xex') ORDER BY name,id LIMIT 5000")
	if err != nil {
		return nil, err
	}
	return readItems(rows)
}

func (e *ConversionEngine) editionFor(ctx context.Context, item Item) string {
	if item.TitleID != "" {
		var edition, region string
		err := e.idx.db.QueryRowContext(ctx,
			"SELECT edition,region FROM title_metadata WHERE title_id=?", item.TitleID).
			Scan(&edition, &region)
		if err == nil {
			if edition != "" {
				return edition
			}
			if region != "" {
				return region
			}
		}
	}
	return ExtractRegion(item.Name)
}

// Sources lists convertible packages, probing ISOs for identity
// (catalog ISOs carry no Title/Media ID). Probing is bounded and
// error-tolerant: an unprobeable ISO still lists with blank identity.
func (e *ConversionEngine) Sources(ctx context.Context, search, format string) ([]ConversionSourceInfo, error) {
	format = strings.ToLower(strings.TrimSpace(format))
	switch format {
	case "", "god", "iso", "xex", "zar":
	default:
		return nil, ErrConversionInvalid
	}
	items, err := e.visibleConversionItems(ctx)
	if err != nil {
		return nil, err
	}
	search = strings.ToLower(strings.TrimSpace(search))
	out := []ConversionSourceInfo{}
	probes := 0
	for _, item := range items {
		if format != "" && item.Kind != format {
			continue
		}
		info := ConversionSourceInfo{
			PackageID: item.ID, TitleID: item.TitleID, MediaID: item.MediaID,
			Name: item.Name, Kind: item.Kind, Format: sourceFormat(item.Kind),
			Disc: int(item.Disc), Discs: int(item.Discs), Size: item.Size,
			Routes: routesForKind(item.Kind),
		}
		if info.Name == "" {
			info.Name = path.Base(item.Path)
		}
		if item.Kind == "iso" && probes < 500 {
			probes++
			if probe, err := e.probeItem(ctx, item); err == nil {
				info.TitleID, info.MediaID = probe.TitleID, probe.MediaID
				info.Disc, info.Discs = probe.Disc, probe.Discs
			}
		}
		if search != "" && !strings.Contains(strings.ToLower(info.Name), search) &&
			!strings.Contains(strings.ToLower(info.TitleID), search) &&
			!strings.Contains(strings.ToLower(info.MediaID), search) {
			continue
		}
		info.Edition = e.editionFor(ctx, item)
		out = append(out, info)
		if len(out) >= 1000 {
			break
		}
	}
	return out, ctx.Err()
}

// TitleSources returns sources and previous outputs for one title.
// ISO sources are matched by probing (bounded); a title with no
// catalog packages still returns its previous outputs.
func (e *ConversionEngine) TitleSources(ctx context.Context, titleID string) ([]ConversionSourceInfo, []ConversionOutput, error) {
	titleID = strings.ToUpper(strings.TrimSpace(titleID))
	if !id.MatchString(titleID) || titleID == "00000000" {
		return nil, nil, ErrConversionInvalid
	}
	all, err := e.Sources(ctx, "", "")
	if err != nil {
		return nil, nil, err
	}
	sources := []ConversionSourceInfo{}
	for _, s := range all {
		if s.TitleID == titleID {
			sources = append(sources, s)
		}
	}
	outputs, err := e.queryOutputs(ctx, "WHERE title_id=?", []any{titleID}, 500)
	if err != nil {
		return nil, nil, err
	}
	return sources, outputs, nil
}

// predictedOutputName is the deterministic primary output path
// (slash-separated, relative to the output root) for an identity.
func predictedOutputName(route ConversionRoute, titleID, mediaID string, disc, discs int) string {
	if titleID == "" || mediaID == "" {
		return ""
	}
	base := titleID + "-" + mediaID
	if discs > 1 && disc > 0 {
		base += fmt.Sprintf("-disc%d", disc)
	}
	switch route {
	case RouteISOToGOD, RouteXEXToGOD:
		return titleID + "/00007000/" + mediaID
	case RouteGODToISO:
		return base + "-reconstructed.iso"
	case RouteISOToXISO, RouteXEXToXISO:
		return base + ".xiso.iso"
	case RouteGODToXEX, RouteISOToXEX:
		return base
	case RouteISOToZAR:
		return base + ".zar"
	}
	return ""
}

// estimateBytes approximates output size from a probe (or catalog
// size when probing failed).
func estimateBytes(route ConversionRoute, item Item, probe ConversionProbe, probed bool) int64 {
	used := item.Size
	if probed && probe.UsedBytes > 0 {
		used = probe.UsedBytes
	}
	switch route {
	case RouteISOToGOD, RouteXEXToGOD:
		return used + used/50 + 256<<10
	case RouteGODToISO:
		// Stored partition plus the XGD3 offset prefix.
		return used + 0x02080000
	case RouteXEXToXISO:
		size := used
		if probed && probe.SizeBytes > 0 {
			size = probe.SizeBytes
		}
		return size + size/20 + 1<<20
	default:
		return used
	}
}

func routeWarnings(route ConversionRoute) []string {
	switch route {
	case RouteGODToISO:
		return []string{"Reconstructed ISO: the game partition is rebuilt at the XGD3 offset with zero-filled video/security partitions. It is not bit-perfect and not the original disc image."}
	case RouteISOToGOD, RouteISOToXISO:
		return []string{"Only the game partition is kept, trimmed to the last used sector; video/security partitions and unused data are dropped."}
	case RouteISOToZAR:
		return []string{"ZAR compression runs on the external Compressatorium service through shared directories; the library is never shared with it."}
	case RouteISOToXEX, RouteGODToXEX:
		return []string{"The extracted folder contains only the game partition file tree."}
	}
	return nil
}

// Plan previews a conversion without writing anything.
func (e *ConversionEngine) Plan(ctx context.Context, packageIDs []int64, route ConversionRoute) (ConversionPlan, error) {
	info, ok := convRouteInfo(route)
	if !ok {
		return ConversionPlan{}, ErrConversionInvalidRoute
	}
	settings, err := e.idx.ConversionSettings(ctx)
	if err != nil {
		return ConversionPlan{}, err
	}
	if available, _ := routeAvailableNow(info, settings); !available {
		return ConversionPlan{}, ErrConversionRouteUnavailable
	}
	if len(packageIDs) == 0 || len(packageIDs) > 1000 {
		return ConversionPlan{}, ErrConversionInvalid
	}
	plan := ConversionPlan{
		Items: []ConversionPlanItem{}, Destination: "/output",
		Warnings: routeWarnings(route),
	}
	if ok, _, _ := e.dirStatus(e.opts.WorkspaceDir); !ok {
		plan.Warnings = append(plan.Warnings, "The conversion workspace is unavailable; configure the workspace mount before converting.")
	}
	if ok, _, _ := e.dirStatus(e.opts.OutputDir); !ok {
		plan.Warnings = append(plan.Warnings, "The conversion output area is unavailable; configure the output mount before converting.")
	}
	if e.sameStoragePool() {
		plan.Warnings = append(plan.Warnings, "Workspace and output share one storage pool; free-space checks account for workspace, intermediate images, staging copies and accumulated outputs together.")
	}
	seenIDs := map[int64]bool{}
	seenNames := map[string]bool{}
	for _, packageID := range packageIDs {
		if packageID < 1 || seenIDs[packageID] {
			return ConversionPlan{}, ErrConversionInvalid
		}
		seenIDs[packageID] = true
		item, missing, err := e.idx.BrowsePackage(ctx, packageID)
		if errors.Is(err, sql.ErrNoRows) || missing {
			return ConversionPlan{}, ErrConversionSourceUnavailable
		}
		if err != nil {
			return ConversionPlan{}, err
		}
		planItem := ConversionPlanItem{
			PackageID: packageID, Name: item.Name, TitleID: item.TitleID,
			MediaID: item.MediaID, Disc: int(item.Disc), Discs: int(item.Discs),
			Route: string(route),
		}
		if planItem.Name == "" {
			planItem.Name = path.Base(item.Path)
		}
		if item.Kind != info.SourceKind {
			planItem.Conflict = fmt.Sprintf("route %s cannot convert a %s source", route, item.Kind)
			plan.Items = append(plan.Items, planItem)
			continue
		}
		probe, probeErr := e.probeItem(ctx, item)
		probed := probeErr == nil
		if probed {
			planItem.TitleID, planItem.MediaID = probe.TitleID, probe.MediaID
			planItem.Disc, planItem.Discs = probe.Disc, probe.Discs
		} else {
			plan.Warnings = append(plan.Warnings,
				fmt.Sprintf("%s could not be probed; identity and size are estimates and conversion may fail.", planItem.Name))
		}
		planItem.EstimatedBytes = estimateBytes(route, item, probe, probed)
		planItem.OutputName = predictedOutputName(route, planItem.TitleID, planItem.MediaID, planItem.Disc, planItem.Discs)
		if planItem.OutputName == "" {
			plan.Warnings = append(plan.Warnings,
				fmt.Sprintf("%s has unknown identity until conversion; its output name cannot be predicted.", planItem.Name))
		} else if seenNames[planItem.OutputName] {
			planItem.Conflict = "duplicate output in this plan: " + planItem.OutputName
		} else {
			seenNames[planItem.OutputName] = true
			if e.outputExists(planItem.OutputName) {
				planItem.Conflict = "output already exists: " + planItem.OutputName
			}
		}
		plan.TotalEstimatedBytes += planItem.EstimatedBytes
		plan.Items = append(plan.Items, planItem)
	}
	return plan, nil
}

// outputExists reports whether a predicted output (or its GOD .data
// sibling) already exists in the output area.
func (e *ConversionEngine) outputExists(relSlash string) bool {
	if relSlash == "" || !filepath.IsAbs(e.opts.OutputDir) {
		return false
	}
	for _, candidate := range []string{relSlash, relSlash + ".data"} {
		if _, err := os.Lstat(filepath.Join(e.opts.OutputDir, filepath.FromSlash(candidate))); err == nil {
			return true
		}
	}
	return false
}
