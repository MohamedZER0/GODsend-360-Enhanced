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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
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
	Concurrency   int     // 1..4, default 1
	CPULimit      float64 // cores, 0 = no explicit limit
	MemoryLimitMB int     // 0 = no explicit limit
	AutoVerify    bool
	// HumanReadableNames names single-file/folder outputs
	// "Game Name (TitleID) Disc N.ext" instead of the deterministic
	// TitleID-MediaID scheme. Default off (existing naming). GOD
	// packages always keep the Aurora TitleID/00007000/MediaID layout.
	HumanReadableNames bool
	// ISOArchive is the separate original-ISO Internet Archive
	// allowlist (distinct from the title-update allowlist).
	ISOArchiveEnabled bool
	ISOArchiveItems   []string
	Compressatorium   CompressatoriumSettings
	LastTestOK        bool
	LastTestError     string
	LastTestVersion   string
	Capabilities      []string
	CapabilityDetails []CompressatoriumCapability
	HasToken          bool
	compressToken     string // internal: resolved secret, never serialized
	compressTokenSet  bool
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
		Capabilities: []string{}, CapabilityDetails: []CompressatoriumCapability{},
		ISOArchiveItems: []string{},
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

var isoArchiveItemID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

const (
	settingConversionConcurrency      = "conversion_concurrency"
	settingConversionCPULimit         = "conversion_cpu_limit"
	settingConversionMemoryLimit      = "conversion_memory_limit_mb"
	settingConversionAutoVerify       = "conversion_auto_verify"
	settingConversionPathMappings     = "conversion_compressatorium_path_mappings"
	settingConversionCapabilities     = "conversion_compressatorium_capabilities"
	settingConversionCapabilityDetail = "conversion_compressatorium_capability_details"
	settingConversionLastTest         = "conversion_compressatorium_last_test"
	settingConversionHumanNames       = "conversion_human_readable_names"
	settingISOArchiveEnabled          = "conversion_iso_archive_enabled"
	settingISOArchiveItems            = "conversion_iso_archive_items"
	compressatoriumProviderName       = "compressatorium"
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
	if v, ok := get(settingConversionCapabilityDetail); ok {
		var details []CompressatoriumCapability
		if json.Unmarshal([]byte(v), &details) == nil && details != nil {
			s.CapabilityDetails = details
		}
	}
	if v, ok := get(settingConversionHumanNames); ok {
		s.HumanReadableNames = v == "1"
	}
	if v, ok := get(settingISOArchiveEnabled); ok {
		s.ISOArchiveEnabled = v == "1"
	}
	if v, ok := get(settingISOArchiveItems); ok {
		var items []string
		if json.Unmarshal([]byte(v), &items) == nil && items != nil {
			s.ISOArchiveItems = items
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
	isoItems, err := validateISOArchiveItems(s.ISOArchiveItems)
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
	isoItemsJSON, err := json.Marshal(isoItems)
	if err != nil {
		return ConversionSettings{}, err
	}
	humanNames, isoEnabled := "0", "0"
	if s.HumanReadableNames {
		humanNames = "1"
	}
	if s.ISOArchiveEnabled {
		isoEnabled = "1"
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
		settingConversionHumanNames:   humanNames,
		settingISOArchiveEnabled:      isoEnabled,
		settingISOArchiveItems:        string(isoItemsJSON),
	} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO app_settings(key,value) VALUES(?,?)
		 ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value); err != nil {
			return ConversionSettings{}, err
		}
	}
	if current.Compressatorium.BaseURL != baseURL {
		// A different service must re-prove its capabilities.
		for _, key := range []string{settingConversionCapabilities, settingConversionCapabilityDetail, settingConversionLastTest} {
			if _, err := tx.ExecContext(ctx, "DELETE FROM app_settings WHERE key=?", key); err != nil {
				return ConversionSettings{}, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return ConversionSettings{}, err
	}
	saved, err := e.idx.ConversionSettings(ctx)
	if err != nil {
		return ConversionSettings{}, err
	}
	// Refresh persisted Compressatorium capabilities after a settings
	// save so route availability reflects the new config immediately.
	// A failed refresh is recorded as last-test state, not a save error.
	if saved.Compressatorium.Enabled && saved.Compressatorium.BaseURL != "" && e.resolve != nil {
		refreshCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
		_, _ = e.TestCompressatorium(refreshCtx)
		cancel()
		if refreshed, err := e.idx.ConversionSettings(ctx); err == nil {
			saved = refreshed
		}
	}
	return saved, nil
}

// validateISOArchiveItems validates the separate original-ISO
// allowlist shape (same identifier shape as title updates, separate
// authorization). Owning a game is not authorization to download it.
func validateISOArchiveItems(items []string) ([]string, error) {
	if len(items) > 32 {
		return nil, ErrConversionInvalidSettings
	}
	out := []string{}
	seen := map[string]bool{}
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if !isoArchiveItemID.MatchString(item) {
			return nil, ErrConversionInvalidSettings
		}
		if !seen[item] {
			seen[item] = true
			out = append(out, item)
		}
	}
	return out, nil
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
			remote == "/" || strings.Contains(remote, "//") ||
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
	ID             int64
	JobID          int64
	PackageID      int64
	SourceOutputID int64  // set when converting a previous output
	Provider       string // native | compressatorium | internet-archive
	Route          string
	Status         string // pending, running, completed, failed, skipped
	Stage          string // preparing|validating|converting|verifying|publishing|completed
	Percent        int    // stage-weighted 0-100 (never 100 before completed)
	Name           string
	TitleID        string
	MediaID        string
	Disc           int
	Discs          int
	Edition        string
	SourceName     string
	SourceKind     string
	BytesDone      int64
	BytesTotal     int64
	SpeedBPS       int64
	OutputName     string
	OutputSize     int64
	OutputFormat   string
	SHA256         string
	ErrorKind      string
	ErrorMessage   string
	Notes          string
	Attempts       int
	UpdatedMS      int64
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
	GameName        string
	Edition         string
	Region          string
	ParentOutputID  int64
	SourceFormat    string
	State           string // present | missing | modified
	VerifiedMS      int64
	Routes          []string // routes valid from this output's format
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
	OutputID       int64 // set for output-sourced items
	Provider       string
	SourceFormat   string
	GameName       string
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
	Provider            string
}

// ConversionPlanRequest selects package and/or previous-output
// sources for one route. Provider is explicit: "" or "native"
// (default) or "compressatorium" (iso-to-xiso / iso-to-zar only).
// There is no silent native fallback for a compressatorium request.
type ConversionPlanRequest struct {
	PackageIDs []int64
	OutputIDs  []int64
	Route      ConversionRoute
	Provider   string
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
	// CompressatoriumState: connected|configured|available|unsupported
	CompressatoriumState string
	MappingStatuses      []CompressatoriumMappingStatus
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
		// Never sit at 100% while verifying/publishing: only a
		// completed job reports 100.
		if j.Status != "completed" {
			percent = min(percent, 99)
		}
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
	rows, err := e.idx.db.QueryContext(ctx, `SELECT id,job_id,package_id,source_output_id,provider,stage,route,status,name,title_id,media_id,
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
		if err := rows.Scan(&item.ID, &item.JobID, &item.PackageID, &item.SourceOutputID,
			&item.Provider, &item.Stage, &item.Route, &item.Status,
			&item.Name, &item.TitleID, &item.MediaID, &item.Disc, &item.Discs, &item.Edition,
			&item.SourceName, &item.SourceKind, &item.BytesDone, &item.BytesTotal, &item.SpeedBPS,
			&item.OutputName, &item.OutputSize, &item.OutputFormat, &item.SHA256,
			&item.ErrorKind, &item.ErrorMessage, &item.Notes, &item.Attempts, &item.UpdatedMS); err != nil {
			return nil, err
		}
		item.Percent = conversionItemPercent(item)
		out = append(out, item)
	}
	return out, rows.Err()
}

// conversionItemPercent is stage-weighted so progress never sits at
// 100% during verifying/publishing.
func conversionItemPercent(item ConversionJobItem) int {
	if item.Status == "completed" || item.Stage == "completed" {
		return 100
	}
	switch item.Stage {
	case "preparing":
		return 2
	case "validating":
		return 5
	case "verifying":
		return 97
	case "publishing":
		return 99
	case "converting":
		if item.BytesTotal > 0 {
			return 5 + int(min(max(item.BytesDone, 0), item.BytesTotal)*90/item.BytesTotal)
		}
		return 50
	default:
		if item.Status == "pending" {
			return 0
		}
		if item.BytesTotal > 0 {
			return min(int(item.BytesDone*95/item.BytesTotal), 95)
		}
		return 0
	}
}

// Outputs lists the inventoried output area contents, newest first.
func (e *ConversionEngine) Outputs(ctx context.Context, limit int) ([]ConversionOutput, error) {
	if limit < 1 || limit > 1000 {
		limit = 500
	}
	return e.queryOutputs(ctx, "", nil, limit)
}

// ConversionOutputQuery filters the outputs inventory.
type ConversionOutputQuery struct {
	Search string // game name, output name, title/media id, edition
	Format string
	State  string // present|missing|modified
	Limit  int
	Offset int
}

// SearchOutputs lists outputs matching the filters, with live
// present/missing/modified state annotation.
func (e *ConversionEngine) SearchOutputs(ctx context.Context, q ConversionOutputQuery) ([]ConversionOutput, error) {
	if q.Limit < 1 || q.Limit > 1000 {
		q.Limit = 500
	}
	if q.Offset < 0 {
		q.Offset = 0
	}
	where := []string{}
	args := []any{}
	if q.Format != "" {
		where = append(where, "format=?")
		args = append(args, q.Format)
	}
	if q.Search != "" {
		like := "%" + strings.ToLower(q.Search) + "%"
		where = append(where, "(lower(game_name) LIKE ? OR lower(name) LIKE ? OR lower(title_id) LIKE ? OR lower(media_id) LIKE ? OR lower(edition) LIKE ? OR lower(source_name) LIKE ?)")
		for range 6 {
			args = append(args, like)
		}
	}
	clause := ""
	if len(where) > 0 {
		clause = "WHERE " + strings.Join(where, " AND ")
	}
	// State is computed from the filesystem, so fetch a bounded
	// superset then filter/page in memory.
	fetch := q.Limit + q.Offset
	if q.State != "" {
		fetch = 5000
	}
	outs, err := e.queryOutputs(ctx, clause, args, fetch)
	if err != nil {
		return nil, err
	}
	if q.State != "" {
		filtered := outs[:0]
		for _, o := range outs {
			if o.State == q.State {
				filtered = append(filtered, o)
			}
		}
		outs = filtered
	}
	if q.Offset >= len(outs) {
		return []ConversionOutput{}, nil
	}
	outs = outs[q.Offset:]
	if len(outs) > q.Limit {
		outs = outs[:q.Limit]
	}
	return outs, nil
}

func (e *ConversionEngine) queryOutputs(ctx context.Context, where string, args []any, limit int) ([]ConversionOutput, error) {
	rows, err := e.idx.db.QueryContext(ctx, `SELECT id,name,format,route,title_id,media_id,disc,discs,size,
	 sha256,source_package_id,source_name,verified,created_ms,game_name,edition,region,
	 parent_output_id,source_format,state,verified_ms FROM conversion_outputs `+where+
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
			&o.Verified, &o.CreatedMS, &o.GameName, &o.Edition, &o.Region,
			&o.ParentOutputID, &o.SourceFormat, &o.State, &o.VerifiedMS); err != nil {
			return nil, err
		}
		o.Routes = routesForOutputFormat(o.Format)
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	for n := range out {
		e.annotateOutputState(ctx, &out[n])
	}
	return out, nil
}

func (e *ConversionEngine) recordOutput(ctx context.Context, o ConversionOutput) (ConversionOutput, error) {
	if o.CreatedMS == 0 {
		o.CreatedMS = tuNowMS()
	}
	if o.State == "" {
		o.State = "present"
	}
	if o.Verified && o.VerifiedMS == 0 {
		o.VerifiedMS = o.CreatedMS
	}
	res, err := e.idx.db.ExecContext(ctx, `INSERT INTO conversion_outputs
	 (name,format,route,title_id,media_id,disc,discs,size,sha256,source_package_id,source_name,verified,created_ms,
	  game_name,edition,region,parent_output_id,source_format,state,verified_ms)
	 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		o.Name, o.Format, o.Route, o.TitleID, o.MediaID, o.Disc, o.Discs, o.Size, o.SHA256,
		o.SourcePackageID, o.SourceName, o.Verified, o.CreatedMS,
		o.GameName, o.Edition, o.Region, o.ParentOutputID, o.SourceFormat, o.State, o.VerifiedMS)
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
	case "invalid_credentials":
		return "Compressatorium rejected the configured token."
	case "provider_unavailable":
		return "The external provider is unreachable."
	case "missing_binary":
		return "Compressatorium reported the tool unavailable: missing binary or prerequisites."
	case "unsupported_version":
		return "This Compressatorium version does not provide that tool; ZAR requires v4.6.0 or newer."
	case "missing_mapping":
		return "Configure Compressatorium shared-directory path mappings first."
	case "iso_archive_disabled":
		return "Original ISO acquisition is disabled or no items are allowlisted. Owning a game is not authorization to download it; only allowlist items you are authorized to obtain."
	case "iso_integrity_failed":
		return "The downloaded ISO failed size/hash/identity verification and was not published."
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

// capabilityRouteFor maps a conversion route to the Compressatorium
// capability id that serves it, or "" when Compressatorium cannot.
func capabilityRouteFor(route ConversionRoute) string {
	switch route {
	case RouteISOToZAR:
		return "iso-to-zar"
	case RouteISOToXISO:
		return "iso-to-xiso-external"
	}
	return ""
}

// compressatoriumOption evaluates the external provider for one route.
func compressatoriumOption(route ConversionRoute, settings ConversionSettings) ConversionProviderOption {
	opt := ConversionProviderOption{Provider: "compressatorium", State: "unsupported"}
	capRoute := capabilityRouteFor(route)
	if capRoute == "" {
		opt.ReasonKind = "unsupported_version"
		opt.Reason = "Compressatorium does not provide this route."
		return opt
	}
	if settings.Compressatorium.BaseURL == "" {
		opt.ReasonKind = "not_configured"
		opt.Reason = "Compressatorium is not configured."
		return opt
	}
	opt.State = "configured"
	if !settings.Compressatorium.Enabled {
		opt.ReasonKind = "disabled"
		opt.Reason = "Compressatorium is disabled."
		return opt
	}
	if settings.LastTestError != "" && !settings.LastTestOK {
		opt.ReasonKind = settings.LastTestError
		opt.Reason = ConversionErrorMessage(settings.LastTestError)
		if opt.Reason == "" || strings.HasPrefix(opt.Reason, "The conversion failed") {
			opt.Reason = "Compressatorium connection test failed; run a connection test."
			opt.ReasonKind = "provider_unavailable"
		}
		return opt
	}
	var detail *CompressatoriumCapability
	for n := range settings.CapabilityDetails {
		if settings.CapabilityDetails[n].Route == capRoute {
			detail = &settings.CapabilityDetails[n]
		}
	}
	available := slices.Contains(settings.Capabilities, capRoute)
	if detail != nil {
		available = detail.Available
	}
	if !settings.LastTestOK && detail == nil {
		opt.ReasonKind = "provider_unavailable"
		opt.Reason = "Compressatorium has not reported capabilities; run a connection test."
		return opt
	}
	opt.State = "connected"
	if !available {
		if detail != nil && detail.ReasonKind != "" {
			opt.ReasonKind, opt.Reason = detail.ReasonKind, detail.Reason
			if detail.ReasonKind == "unsupported_version" {
				opt.State = "unsupported"
			}
		} else {
			opt.ReasonKind = "unsupported_version"
			opt.Reason = "Compressatorium has not reported this capability."
			opt.State = "unsupported"
		}
		return opt
	}
	if len(settings.Compressatorium.PathMappings) == 0 {
		opt.ReasonKind = "missing_mapping"
		opt.Reason = "Configure Compressatorium shared-directory path mappings first."
		return opt
	}
	opt.Available = true
	opt.State = "available"
	return opt
}

// routeProviders lists provider options for a route.
func routeProviders(info ConversionRouteInfo, settings ConversionSettings) []ConversionProviderOption {
	native := ConversionProviderOption{Provider: "native", Available: info.Available, State: "available"}
	if !info.Available {
		native.State = "unsupported"
		native.ReasonKind = "unsupported_version"
		native.Reason = info.UnavailableReason
	}
	if capabilityRouteFor(info.Route) == "" {
		return []ConversionProviderOption{native}
	}
	return []ConversionProviderOption{native, compressatoriumOption(info.Route, settings)}
}

// normalizeProvider validates an explicit provider selection.
// Default is native; iso-to-zar has no native writer so its default
// (and only) provider is compressatorium.
func normalizeProvider(route ConversionRoute, provider string) (string, error) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	switch provider {
	case "":
		if route == RouteISOToZAR {
			return "compressatorium", nil
		}
		return "native", nil
	case "native":
		if route == RouteISOToZAR {
			return "", ErrConversionRouteUnavailable
		}
		return "native", nil
	case "compressatorium":
		if capabilityRouteFor(route) == "" {
			return "", ErrConversionRouteUnavailable
		}
		return "compressatorium", nil
	default:
		return "", ErrConversionInvalid
	}
}

// routeAvailableNow reports whether a route can run with the given
// provider under current settings.
func routeAvailableNow(info ConversionRouteInfo, settings ConversionSettings, provider string) (bool, string, string) {
	for _, opt := range routeProviders(info, settings) {
		if opt.Provider == provider {
			return opt.Available, opt.Reason, opt.ReasonKind
		}
	}
	return false, "Unknown provider.", "unsupported_version"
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
		routes[n].Providers = routeProviders(routes[n], settings)
		// Route-level availability = any provider can run it.
		routes[n].Available = false
		routes[n].UnavailableReason, routes[n].ReasonKind = "", ""
		for _, opt := range routes[n].Providers {
			if opt.Available {
				routes[n].Available = true
				routes[n].UnavailableReason, routes[n].ReasonKind = "", ""
				break
			}
			if routes[n].UnavailableReason == "" && opt.Reason != "" {
				routes[n].UnavailableReason, routes[n].ReasonKind = opt.Reason, opt.ReasonKind
			}
		}
	}
	summary := ConversionSummary{
		WorkspaceAvailable: workspaceOK, OutputAvailable: outputOK,
		DownloadsAvailable: downloadsOK,
		WorkspaceFreeBytes: workspaceFree, OutputFreeBytes: outputFree,
		Routes: routes, Settings: settings,
		CompressatoriumState: compressatoriumState(settings),
		MappingStatuses:      e.mappingStatuses(settings, false),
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

func compressatoriumState(settings ConversionSettings) string {
	zar := compressatoriumOption(RouteISOToZAR, settings)
	xiso := compressatoriumOption(RouteISOToXISO, settings)
	for _, opt := range []ConversionProviderOption{zar, xiso} {
		if opt.State == "available" {
			return "available"
		}
	}
	for _, opt := range []ConversionProviderOption{zar, xiso} {
		if opt.State == "connected" {
			return "connected"
		}
	}
	for _, opt := range []ConversionProviderOption{zar, xiso} {
		if opt.State == "configured" {
			return "configured"
		}
	}
	return "unsupported"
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

// sanitizeGameNameForFile makes a game name safe as one path component.
func sanitizeGameNameForFile(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r < 0x20 || r == 0x7f || strings.ContainsRune(`/\\:*?"<>|`, r):
			b.WriteRune(' ')
		default:
			b.WriteRune(r)
		}
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	out = strings.Trim(out, ". ")
	if len(out) > 120 {
		out = strings.TrimSpace(out[:120])
	}
	return out
}

// outputNameFor predicts the output name honoring the human-readable
// naming setting. GOD layout is never renamed. Collision handling is
// fail-closed at plan/publish time.
func outputNameFor(settings ConversionSettings, route ConversionRoute, gameName, titleID, mediaID string, disc, discs int) string {
	deterministic := predictedOutputName(route, titleID, mediaID, disc, discs)
	if !settings.HumanReadableNames || deterministic == "" ||
		route == RouteISOToGOD || route == RouteXEXToGOD {
		return deterministic
	}
	name := sanitizeGameNameForFile(gameName)
	if name == "" {
		return deterministic
	}
	stem := fmt.Sprintf("%s (%s)", name, titleID)
	if disc > 0 {
		stem += fmt.Sprintf(" Disc %d", disc)
	}
	switch route {
	case RouteGODToISO:
		return stem + ".iso"
	case RouteISOToXISO, RouteXEXToXISO:
		return stem + ".xiso.iso"
	case RouteISOToZAR:
		return stem + ".zar"
	case RouteGODToXEX, RouteISOToXEX:
		return stem
	}
	return deterministic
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

// gameNameFor resolves a display game name: user/canonical title
// correction first, then the fallback (package/output name).
func (e *ConversionEngine) gameNameFor(ctx context.Context, titleID, fallback string) string {
	if titleID != "" {
		var user, canonical string
		err := e.idx.db.QueryRowContext(ctx,
			"SELECT user_title,canonical_title FROM title_metadata WHERE title_id=?", titleID).
			Scan(&user, &canonical)
		if err == nil {
			if strings.TrimSpace(user) != "" {
				return user
			}
			if strings.TrimSpace(canonical) != "" {
				return canonical
			}
		}
	}
	return fallback
}

func (e *ConversionEngine) regionFor(ctx context.Context, titleID, fallback string) string {
	if titleID != "" {
		var region string
		if err := e.idx.db.QueryRowContext(ctx,
			"SELECT region FROM title_metadata WHERE title_id=?", titleID).Scan(&region); err == nil && region != "" {
			return region
		}
	}
	return ExtractRegion(fallback)
}

// routesForOutputFormat lists routes valid from an output format.
func routesForOutputFormat(format string) []string {
	switch format {
	case string(FormatISOOriginal), string(FormatISOReconstructed), string(FormatXISOTrimmed):
		return []string{string(RouteISOToGOD), string(RouteISOToXEX), string(RouteISOToXISO), string(RouteISOToZAR)}
	case string(FormatXEXExtracted):
		return []string{string(RouteXEXToXISO), string(RouteXEXToGOD)}
	case string(FormatGOD):
		return []string{string(RouteGODToISO), string(RouteGODToXEX)}
	}
	return []string{}
}

// outputSourceKind maps an output format to the core source kind.
func outputSourceKind(format string) string {
	switch format {
	case string(FormatISOOriginal), string(FormatISOReconstructed), string(FormatXISOTrimmed):
		return "iso"
	case string(FormatXEXExtracted):
		return "xex"
	case string(FormatGOD):
		return "god"
	}
	return ""
}

// Plan previews a conversion without writing anything.
func (e *ConversionEngine) Plan(ctx context.Context, packageIDs []int64, route ConversionRoute) (ConversionPlan, error) {
	return e.PlanWithOptions(ctx, ConversionPlanRequest{PackageIDs: packageIDs, Route: route})
}

// PlanWithOptions previews package- and/or output-sourced conversions
// with an explicit provider selection.
func (e *ConversionEngine) PlanWithOptions(ctx context.Context, req ConversionPlanRequest) (ConversionPlan, error) {
	route := req.Route
	info, ok := convRouteInfo(route)
	if !ok {
		return ConversionPlan{}, ErrConversionInvalidRoute
	}
	provider, err := normalizeProvider(route, req.Provider)
	if err != nil {
		return ConversionPlan{}, err
	}
	settings, err := e.idx.ConversionSettings(ctx)
	if err != nil {
		return ConversionPlan{}, err
	}
	if available, _, _ := routeAvailableNow(info, settings, provider); !available {
		return ConversionPlan{}, ErrConversionRouteUnavailable
	}
	total := len(req.PackageIDs) + len(req.OutputIDs)
	if total == 0 || total > 1000 {
		return ConversionPlan{}, ErrConversionInvalid
	}
	plan := ConversionPlan{
		Items: []ConversionPlanItem{}, Destination: "/output",
		Warnings: routeWarnings(route), Provider: provider,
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
	seenNames := map[string]bool{}
	addConflictChecks := func(planItem *ConversionPlanItem) {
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
		plan.Items = append(plan.Items, *planItem)
	}
	seenIDs := map[int64]bool{}
	for _, packageID := range req.PackageIDs {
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
			PackageID: packageID, Provider: provider, SourceFormat: sourceFormat(item.Kind),
			Name: item.Name, TitleID: item.TitleID,
			MediaID: item.MediaID, Disc: int(item.Disc), Discs: int(item.Discs),
			Route: string(route),
		}
		if planItem.Name == "" {
			planItem.Name = path.Base(item.Path)
		}
		planItem.GameName = e.gameNameFor(ctx, planItem.TitleID, planItem.Name)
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
			planItem.GameName = e.gameNameFor(ctx, planItem.TitleID, planItem.Name)
		} else {
			plan.Warnings = append(plan.Warnings,
				fmt.Sprintf("%s could not be probed; identity and size are estimates and conversion may fail.", planItem.Name))
		}
		planItem.EstimatedBytes = estimateBytes(route, item, probe, probed)
		planItem.OutputName = outputNameFor(settings, route, planItem.GameName, planItem.TitleID, planItem.MediaID, planItem.Disc, planItem.Discs)
		addConflictChecks(&planItem)
	}
	seenOutputs := map[int64]bool{}
	for _, outputID := range req.OutputIDs {
		if outputID < 1 || seenOutputs[outputID] {
			return ConversionPlan{}, ErrConversionInvalid
		}
		seenOutputs[outputID] = true
		output, err := e.outputByID(ctx, outputID)
		if err != nil {
			return ConversionPlan{}, err
		}
		planItem := ConversionPlanItem{
			OutputID: outputID, Provider: provider, SourceFormat: output.Format,
			Name: output.Name, GameName: output.GameName, TitleID: output.TitleID,
			MediaID: output.MediaID, Disc: output.Disc, Discs: output.Discs,
			Route: string(route),
		}
		if planItem.GameName == "" {
			planItem.GameName = e.gameNameFor(ctx, output.TitleID, output.SourceName)
		}
		if !slices.Contains(routesForOutputFormat(output.Format), string(route)) {
			planItem.Conflict = fmt.Sprintf("route %s cannot convert a %s output", route, output.Format)
			plan.Items = append(plan.Items, planItem)
			continue
		}
		if output.State != "present" {
			planItem.Conflict = fmt.Sprintf("source output is %s", output.State)
			plan.Items = append(plan.Items, planItem)
			continue
		}
		planItem.EstimatedBytes = estimateBytes(route, Item{Size: output.Size}, ConversionProbe{}, false)
		planItem.OutputName = outputNameFor(settings, route, planItem.GameName, planItem.TitleID, planItem.MediaID, planItem.Disc, planItem.Discs)
		addConflictChecks(&planItem)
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
