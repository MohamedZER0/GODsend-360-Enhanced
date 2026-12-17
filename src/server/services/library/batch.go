package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Phase 5A.1 persistent metadata/artwork batch jobs.
//
// A job processes each unique visible Title ID once (never per disc or
// package) through the enabled providers in configured priority order.
// Progress, per-title outcomes and sanitized failure kinds are stored in
// SQLite (schema 5), so a job survives restarts: a job found "running" at
// startup is reconciled to "interrupted" and can be resumed or have its
// failures retried. Manual/selected artwork is never reselected or
// overwritten; provider artwork is only added to the local cache.
//
// The library package deliberately does not import the metadata providers:
// the server adapts them to BatchProvider and classifies their errors into
// BatchError kinds. Raw provider errors, URLs and credentials are never
// persisted or returned.

const (
	BatchModeAll           = "all"            // metadata + artwork, all titles
	BatchModeMissingCovers = "missing-covers" // artwork, titles without a selected cover
	BatchModeMetadataOnly  = "metadata-only"  // metadata, all titles
	BatchModeArtworkOnly   = "artwork-only"   // artwork, all titles
	BatchModeSelected      = "selected"       // force refresh of explicit Title IDs
)

var (
	ErrBatchBusy       = errors.New("library: a metadata batch job is already active")
	ErrBatchInvalid    = errors.New("library: invalid metadata batch request")
	ErrBatchTransition = errors.New("library: metadata batch job cannot do that now")
	ErrBatchTitle      = errors.New("library: title is not in the visible catalog")
	ErrNoProviders     = errors.New("library: no metadata provider is enabled")
)

// BatchArtworkCandidate is one provider artwork offer. URL is opaque to the
// library: it is handed back to the same provider's FetchArtwork and is
// never persisted, logged or returned to clients.
type BatchArtworkCandidate struct {
	Kind        string // cover, background, banner, icon
	URL         string
	ProviderRef string
	External    bool // hosted outside the provider host; passed back untouched
}

type BatchLookup struct {
	CanonicalTitle string
	Description    string
	Publisher      string
	Developer      string
	ReleaseDate    string
	Region         string
	Edition        string
	ProviderRef    string
	Artwork        []BatchArtworkCandidate
	// Partial/Warnings mirror the provider result: part of the answer is
	// missing (e.g. covers failed but metadata arrived). The engine stores
	// what exists and records per-part success accurately.
	Partial  bool
	Warnings []string
}

func (l BatchLookup) hasMetadata() bool {
	return l.CanonicalTitle != "" || l.Description != "" || l.Publisher != "" ||
		l.Developer != "" || l.ReleaseDate != "" || l.Region != "" || l.Edition != ""
}

// BatchProvider is the narrow provider surface the batch engine needs.
type BatchProvider interface {
	Name() string
	Lookup(ctx context.Context, titleID, name string) (BatchLookup, error)
	FetchArtwork(ctx context.Context, c BatchArtworkCandidate) ([]byte, error)
}

// BatchError carries a sanitized failure kind. Adapters must return this
// (wrapping is fine) instead of raw provider errors.
type BatchError struct{ Kind string }

func (e *BatchError) Error() string { return "library: batch provider error: " + e.Kind }

// Sanitized failure kinds stored per title and exposed to clients.
var batchErrorKinds = map[string]bool{
	"not_found": true, "provider_disabled": true, "malformed_response": true,
	"untrusted_destination": true, "provider_unavailable": true,
	"timeout": true, "rate_limited": true, "no_metadata": true,
	"no_artwork": true, "invalid_artwork": true,
	"auth_failed": true, "unsupported_media": true,
	// Title-update kinds (Phase 5B), same sanitized-error contract.
	"invalid_package": true, "content_id_mismatch": true,
	"hash_mismatch": true, "size_mismatch": true,
	"insufficient_space": true, "downloads_unavailable": true,
	"incompatible_update": true, "unsafe_path": true, "file_missing": true,
}

func batchErrorKind(err error) string {
	var be *BatchError
	if errors.As(err, &be) && batchErrorKinds[be.Kind] {
		return be.Kind
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	return "provider_unavailable"
}

func batchRetryable(kind string) bool {
	switch kind {
	case "provider_unavailable", "timeout", "rate_limited":
		return true
	}
	return false
}

// ---- Settings (app_settings, schema 4) -----------------------------------

const (
	settingProviderPriority = "metadata_provider_priority"
	settingAutoRetrieve     = "metadata_auto_retrieve_missing"
	settingConcurrency      = "metadata_batch_concurrency"
	settingTimeoutSeconds   = "metadata_batch_timeout_seconds"
	settingIntervalMS       = "metadata_batch_min_interval_ms"
)

// BatchSettings are the persisted operator settings for batch jobs.
// ProviderPriority is an ordering of provider names; an empty list means
// the server's default order. AutoRetrieveMissing is opt-in (default off):
// when on, a missing-covers job is started after each successful scan.
type BatchSettings struct {
	ProviderPriority      []string
	AutoRetrieveMissing   bool
	Concurrency           int // default 2, range 1..8
	RequestTimeoutSeconds int // default 30, range 5..120
	MinRequestIntervalMS  int // default 250, range 0..5000
}

func DefaultBatchSettings() BatchSettings {
	return BatchSettings{
		ProviderPriority: []string{}, Concurrency: 2,
		RequestTimeoutSeconds: 30, MinRequestIntervalMS: 250,
	}
}

func (i *Index) getSetting(ctx context.Context, key string) (string, bool, error) {
	var v string
	err := i.db.QueryRowContext(ctx, "SELECT value FROM app_settings WHERE key=?", key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return v, err == nil, err
}

func (i *Index) BatchSettings(ctx context.Context) (BatchSettings, error) {
	s := DefaultBatchSettings()
	if v, ok, err := i.getSetting(ctx, settingProviderPriority); err != nil {
		return s, err
	} else if ok {
		var names []string
		if json.Unmarshal([]byte(v), &names) == nil {
			s.ProviderPriority = names
		}
	}
	if v, ok, err := i.getSetting(ctx, settingAutoRetrieve); err != nil {
		return s, err
	} else if ok {
		s.AutoRetrieveMissing = v == "1"
	}
	for _, f := range []struct {
		key string
		dst *int
		lo  int
		hi  int
	}{
		{settingConcurrency, &s.Concurrency, 1, 8},
		{settingTimeoutSeconds, &s.RequestTimeoutSeconds, 5, 120},
		{settingIntervalMS, &s.MinRequestIntervalMS, 0, 5000},
	} {
		v, ok, err := i.getSetting(ctx, f.key)
		if err != nil {
			return s, err
		}
		if ok {
			if n, err := strconv.Atoi(v); err == nil && n >= f.lo && n <= f.hi {
				*f.dst = n
			}
		}
	}
	if s.ProviderPriority == nil {
		s.ProviderPriority = []string{}
	}
	return s, nil
}

func validateBatchSettings(s BatchSettings) error {
	if len(s.ProviderPriority) > 16 {
		return ErrBatchInvalid
	}
	seen := map[string]bool{}
	for _, name := range s.ProviderPriority {
		if !providerName.MatchString(name) || seen[name] {
			return ErrBatchInvalid
		}
		seen[name] = true
	}
	if s.Concurrency < 1 || s.Concurrency > 8 ||
		s.RequestTimeoutSeconds < 5 || s.RequestTimeoutSeconds > 120 ||
		s.MinRequestIntervalMS < 0 || s.MinRequestIntervalMS > 5000 {
		return ErrBatchInvalid
	}
	return nil
}

func (i *Index) SetBatchSettings(ctx context.Context, s BatchSettings) error {
	if err := validateBatchSettings(s); err != nil {
		return err
	}
	priority, err := json.Marshal(s.ProviderPriority)
	if err != nil {
		return err
	}
	auto := "0"
	if s.AutoRetrieveMissing {
		auto = "1"
	}
	tx, err := i.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for key, value := range map[string]string{
		settingProviderPriority: string(priority),
		settingAutoRetrieve:     auto,
		settingConcurrency:      strconv.Itoa(s.Concurrency),
		settingTimeoutSeconds:   strconv.Itoa(s.RequestTimeoutSeconds),
		settingIntervalMS:       strconv.Itoa(s.MinRequestIntervalMS),
	} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO app_settings(key,value) VALUES(?,?)
		 ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ---- Job records ----------------------------------------------------------

type BatchJob struct {
	ID          int64
	Mode        string
	Status      string // running, paused, interrupted, completed, cancelled, failed
	Force       bool
	Trigger     string // manual, scan
	Concurrency int
	Total       int
	Created     time.Time
	Started     time.Time // zero when never started
	Finished    time.Time // zero while active
	Error       string    // sanitized kind, e.g. "interrupted"
	// Progress counts derived from item rows. Done is terminal items;
	// Remaining is Total-Done (pending plus currently running).
	Done, Success, Partial, Failed, Skipped, Remaining, Running int
}

type BatchItem struct {
	JobID         int64
	TitleID       string
	Name          string
	Status        string // pending, running, success, partial, failed, skipped
	MetadataOK    bool
	ArtworkOK     bool
	ArtworkStored int
	Attempts      int // provider requests made for this title in the last run
	ErrorKind     string
	Provider      string // provider that supplied data, when any
	Updated       time.Time
}

type BatchRequest struct {
	Mode     string
	TitleIDs []string // required for BatchModeSelected, rejected otherwise
	Force    bool     // implied by BatchModeSelected
	Trigger  string   // "" or "manual", or "scan"
}

const batchJobColumns = `j.id,j.mode,j.status,j.force,j.trigger_source,j.concurrency,j.total,
 j.created_ms,j.started_ms,j.finished_ms,j.error,
 count(i.title_id),
 coalesce(sum(i.status='success'),0),coalesce(sum(i.status='partial'),0),
 coalesce(sum(i.status='failed'),0),coalesce(sum(i.status='skipped'),0),
 coalesce(sum(i.status='running'),0)`

const batchJobFrom = ` FROM metadata_jobs j LEFT JOIN metadata_job_items i ON i.job_id=j.id `

func scanBatchJob(row interface{ Scan(...any) error }) (BatchJob, error) {
	var j BatchJob
	var created, started, finished int64
	var items int
	err := row.Scan(&j.ID, &j.Mode, &j.Status, &j.Force, &j.Trigger, &j.Concurrency,
		&j.Total, &created, &started, &finished, &j.Error, &items,
		&j.Success, &j.Partial, &j.Failed, &j.Skipped, &j.Running)
	if err != nil {
		return j, err
	}
	j.Created = time.UnixMilli(created).UTC()
	if started > 0 {
		j.Started = time.UnixMilli(started).UTC()
	}
	if finished > 0 {
		j.Finished = time.UnixMilli(finished).UTC()
	}
	j.Done = j.Success + j.Partial + j.Failed + j.Skipped
	j.Remaining = max(0, j.Total-j.Done)
	return j, nil
}

func (i *Index) BatchJob(ctx context.Context, id int64) (BatchJob, error) {
	return scanBatchJob(i.db.QueryRowContext(ctx,
		"SELECT "+batchJobColumns+batchJobFrom+"WHERE j.id=? GROUP BY j.id", id))
}

func (i *Index) BatchJobs(ctx context.Context, limit int) ([]BatchJob, error) {
	if limit < 1 || limit > 100 {
		limit = 50
	}
	rows, err := i.db.QueryContext(ctx,
		"SELECT "+batchJobColumns+batchJobFrom+"GROUP BY j.id ORDER BY j.id DESC LIMIT ?", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BatchJob{}
	for rows.Next() {
		j, err := scanBatchJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// BatchItems returns one page of per-title outcomes, optionally filtered by
// item status, plus the unfiltered-by-page total for that filter.
func (i *Index) BatchItems(ctx context.Context, jobID int64, status string, limit, offset int) ([]BatchItem, int, error) {
	switch status {
	case "", "pending", "running", "success", "partial", "failed", "skipped":
	default:
		return nil, 0, ErrBatchInvalid
	}
	if limit < 1 || limit > 500 || offset < 0 {
		return nil, 0, ErrBatchInvalid
	}
	if _, err := i.BatchJob(ctx, jobID); err != nil {
		return nil, 0, err
	}
	var total int
	if err := i.db.QueryRowContext(ctx,
		"SELECT count(*) FROM metadata_job_items WHERE job_id=? AND (?='' OR status=?)",
		jobID, status, status).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := i.db.QueryContext(ctx, `SELECT job_id,title_id,name,status,metadata_ok,
	 artwork_ok,artwork_stored,attempts,error_kind,provider,updated_ms
	 FROM metadata_job_items WHERE job_id=? AND (?='' OR status=?)
	 ORDER BY title_id LIMIT ? OFFSET ?`, jobID, status, status, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []BatchItem{}
	for rows.Next() {
		var it BatchItem
		var updated int64
		if err := rows.Scan(&it.JobID, &it.TitleID, &it.Name, &it.Status, &it.MetadataOK,
			&it.ArtworkOK, &it.ArtworkStored, &it.Attempts, &it.ErrorKind, &it.Provider,
			&updated); err != nil {
			return nil, 0, err
		}
		if updated > 0 {
			it.Updated = time.UnixMilli(updated).UTC()
		}
		out = append(out, it)
	}
	return out, total, rows.Err()
}

// ---- Title selection ------------------------------------------------------

type batchTitle struct{ id, name string }

// batchTitles snapshots the unique titles a mode applies to. Only visible
// (non-sensitive, present) packages count, through the same privacy filter
// as Browse. Batch modes other than selected cover titles with at least one
// base package; selected titles may be any visible title.
func (i *Index) batchTitles(ctx context.Context, mode string, titleIDs []string) ([]batchTitle, error) {
	items, err := i.visibleItems(ctx)
	if err != nil {
		return nil, err
	}
	baseName := map[string]string{}
	anyName := map[string]string{}
	for _, it := range items {
		if !knownID(it.TitleID) {
			continue
		}
		if _, ok := anyName[it.TitleID]; !ok {
			anyName[it.TitleID] = CleanDisplayName(it.Name)
		}
		if baseKind(it.Kind) {
			if _, ok := baseName[it.TitleID]; !ok {
				baseName[it.TitleID] = CleanDisplayName(it.Name)
			}
		}
	}
	var out []batchTitle
	switch mode {
	case BatchModeSelected:
		seen := map[string]bool{}
		for _, raw := range titleIDs {
			id := strings.ToUpper(strings.TrimSpace(raw))
			if !validTitleID(id) {
				return nil, ErrBatchInvalid
			}
			if seen[id] {
				continue
			}
			seen[id] = true
			name, ok := anyName[id]
			if !ok {
				return nil, fmt.Errorf("%w: %s", ErrBatchTitle, id)
			}
			out = append(out, batchTitle{id, name})
		}
		if len(out) == 0 {
			return nil, ErrBatchInvalid
		}
	case BatchModeAll, BatchModeMetadataOnly, BatchModeArtworkOnly, BatchModeMissingCovers:
		var covered map[string]bool
		if mode == BatchModeMissingCovers {
			covered = map[string]bool{}
			rows, err := i.db.QueryContext(ctx,
				"SELECT DISTINCT title_id FROM artwork WHERE kind='cover' AND selected=1")
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					return nil, err
				}
				covered[id] = true
			}
			if err := rows.Err(); err != nil {
				return nil, err
			}
		}
		for id, name := range baseName {
			if covered[id] {
				continue
			}
			out = append(out, batchTitle{id, name})
		}
	default:
		return nil, ErrBatchInvalid
	}
	slices.SortFunc(out, func(a, b batchTitle) int { return strings.Compare(a.id, b.id) })
	return out, nil
}

// ---- Engine ---------------------------------------------------------------

type BatchEngineOptions struct {
	MaxAttempts int           // provider request attempts, default 3
	BackoffBase time.Duration // first retry delay, doubled per attempt, default 500ms
}

type rateLimiter struct {
	mu       sync.Mutex
	interval time.Duration
	next     time.Time
}

func (r *rateLimiter) wait(ctx context.Context) error {
	if r.interval <= 0 {
		return ctx.Err()
	}
	r.mu.Lock()
	slot := time.Now()
	if r.next.After(slot) {
		slot = r.next
	}
	r.next = slot.Add(r.interval)
	r.mu.Unlock()
	return sleepCtx(ctx, time.Until(slot))
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// BatchEngine runs at most one batch job at a time. Like Jobs it requires
// exclusive ownership of the service data directory; construction performs
// restart reconciliation for jobs a previous process left running.
type BatchEngine struct {
	idx     *Index
	resolve func(ctx context.Context) ([]BatchProvider, error)
	opts    BatchEngineOptions

	mu       sync.Mutex
	activeID int64
	cancel   context.CancelFunc
	closing  bool
	wg       sync.WaitGroup
}

func NewBatchEngine(idx *Index, resolve func(ctx context.Context) ([]BatchProvider, error), opts BatchEngineOptions) (*BatchEngine, error) {
	if opts.MaxAttempts < 1 {
		opts.MaxAttempts = 3
	}
	if opts.BackoffBase <= 0 {
		opts.BackoffBase = 500 * time.Millisecond
	}
	ctx := context.Background()
	if _, err := idx.db.ExecContext(ctx,
		"UPDATE metadata_jobs SET status='interrupted',error='interrupted' WHERE status='running'"); err != nil {
		return nil, err
	}
	if _, err := idx.db.ExecContext(ctx,
		"UPDATE metadata_job_items SET status='pending' WHERE status='running'"); err != nil {
		return nil, err
	}
	return &BatchEngine{idx: idx, resolve: resolve, opts: opts}, nil
}

// Close stops the active job's workers and leaves it interrupted (resumable
// after restart), exactly like a crash would. A paused job stays paused.
func (e *BatchEngine) Close() {
	e.mu.Lock()
	e.closing = true
	if e.cancel != nil {
		e.cancel()
	}
	e.mu.Unlock()
	e.wg.Wait()
	ctx := context.Background()
	_, _ = e.idx.db.ExecContext(ctx,
		"UPDATE metadata_jobs SET status='interrupted',error='interrupted' WHERE status='running'")
	_, _ = e.idx.db.ExecContext(ctx,
		"UPDATE metadata_job_items SET status='pending' WHERE status='running'")
}

func (e *BatchEngine) providers(ctx context.Context) ([]BatchProvider, error) {
	providers, err := e.resolve(ctx)
	if err != nil {
		return nil, err
	}
	if len(providers) == 0 {
		return nil, ErrNoProviders
	}
	return providers, nil
}

// Start validates, persists and launches a job. With no titles to process
// the job is recorded as already completed. It fails with ErrNoProviders
// (creating nothing) when no provider is enabled, and ErrBatchBusy when
// another job is running or paused.
func (e *BatchEngine) Start(ctx context.Context, req BatchRequest) (BatchJob, error) {
	switch req.Mode {
	case BatchModeAll, BatchModeMissingCovers, BatchModeMetadataOnly, BatchModeArtworkOnly:
		if len(req.TitleIDs) > 0 {
			return BatchJob{}, ErrBatchInvalid
		}
	case BatchModeSelected:
		if len(req.TitleIDs) == 0 || len(req.TitleIDs) > 500 {
			return BatchJob{}, ErrBatchInvalid
		}
		req.Force = true
	default:
		return BatchJob{}, ErrBatchInvalid
	}
	if req.Trigger == "" {
		req.Trigger = "manual"
	}
	if req.Trigger != "manual" && req.Trigger != "scan" {
		return BatchJob{}, ErrBatchInvalid
	}
	providers, err := e.providers(ctx)
	if err != nil {
		return BatchJob{}, err
	}
	settings, err := e.idx.BatchSettings(ctx)
	if err != nil {
		return BatchJob{}, err
	}
	titles, err := e.idx.batchTitles(ctx, req.Mode, req.TitleIDs)
	if err != nil {
		return BatchJob{}, err
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	status := "running"
	var finished int64
	if len(titles) == 0 {
		status = "completed"
		finished = now.UnixMilli()
	}
	tx, err := e.idx.db.BeginTx(ctx, nil)
	if err != nil {
		return BatchJob{}, err
	}
	defer tx.Rollback()
	var id int64
	err = tx.QueryRowContext(ctx, `INSERT INTO metadata_jobs
	 (mode,status,force,trigger_source,concurrency,total,created_ms,started_ms,finished_ms)
	 VALUES(?,?,?,?,?,?,?,?,?) RETURNING id`,
		req.Mode, status, req.Force, req.Trigger, settings.Concurrency, len(titles),
		now.UnixMilli(), now.UnixMilli(), finished).Scan(&id)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint") {
			return BatchJob{}, ErrBatchBusy
		}
		return BatchJob{}, err
	}
	for _, t := range titles {
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO metadata_job_items(job_id,title_id,name,updated_ms) VALUES(?,?,?,?)",
			id, t.id, t.name, now.UnixMilli()); err != nil {
			return BatchJob{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint") {
			return BatchJob{}, ErrBatchBusy
		}
		return BatchJob{}, err
	}
	job, err := e.idx.BatchJob(ctx, id)
	if err != nil {
		return BatchJob{}, err
	}
	if status == "running" {
		e.launch(job, providers, settings)
	}
	return job, nil
}

// MaybeAutoRetrieve starts a missing-covers job after a scan when the
// operator opted in. Busy, no-provider and nothing-missing are silent
// no-ops; it never blocks or fails the scan.
func (e *BatchEngine) MaybeAutoRetrieve(ctx context.Context) {
	settings, err := e.idx.BatchSettings(ctx)
	if err != nil || !settings.AutoRetrieveMissing {
		return
	}
	titles, err := e.idx.batchTitles(ctx, BatchModeMissingCovers, nil)
	if err != nil || len(titles) == 0 {
		return
	}
	_, _ = e.Start(ctx, BatchRequest{Mode: BatchModeMissingCovers, Trigger: "scan"})
}

func (e *BatchEngine) launch(job BatchJob, providers []BatchProvider, settings BatchSettings) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closing || e.activeID == job.ID {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.activeID, e.cancel = job.ID, cancel
	e.wg.Add(1)
	go e.run(ctx, job, providers, settings)
}

func (e *BatchEngine) isActive(id int64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.activeID == id
}

// transition flips a job between statuses, mapping missing rows and wrong
// states to sanitized errors.
func (e *BatchEngine) transition(ctx context.Context, id int64, to string, from ...string) error {
	placeholders := strings.Repeat("?,", len(from))
	args := []any{to, id}
	for _, s := range from {
		args = append(args, s)
	}
	res, err := e.idx.db.ExecContext(ctx,
		"UPDATE metadata_jobs SET status=? WHERE id=? AND status IN ("+
			strings.TrimSuffix(placeholders, ",")+")", args...)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint") {
			return ErrBatchBusy
		}
		return err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return nil
	}
	if _, err := e.idx.BatchJob(ctx, id); err != nil {
		return err // sql.ErrNoRows when absent
	}
	return ErrBatchTransition
}

func (e *BatchEngine) Pause(ctx context.Context, id int64) (BatchJob, error) {
	if err := e.transition(ctx, id, "paused", "running"); err != nil {
		return BatchJob{}, err
	}
	return e.idx.BatchJob(ctx, id)
}

// Resume continues a paused or interrupted job. Providers are re-resolved,
// so configuration changes since the job started take effect.
func (e *BatchEngine) Resume(ctx context.Context, id int64) (BatchJob, error) {
	job, err := e.idx.BatchJob(ctx, id)
	if err != nil {
		return BatchJob{}, err
	}
	if job.Status != "paused" && job.Status != "interrupted" {
		return BatchJob{}, ErrBatchTransition
	}
	providers, err := e.providers(ctx)
	if err != nil {
		return BatchJob{}, err
	}
	settings, err := e.idx.BatchSettings(ctx)
	if err != nil {
		return BatchJob{}, err
	}
	if err := e.transition(ctx, id, "running", "paused", "interrupted"); err != nil {
		return BatchJob{}, err
	}
	_, _ = e.idx.db.ExecContext(ctx,
		"UPDATE metadata_jobs SET error='' WHERE id=?", id)
	job, err = e.idx.BatchJob(ctx, id)
	if err != nil {
		return BatchJob{}, err
	}
	e.launch(job, providers, settings)
	return job, nil
}

// Cancel stops a job. In-flight titles are abandoned (recorded skipped,
// not failed) and unprocessed titles are marked skipped.
func (e *BatchEngine) Cancel(ctx context.Context, id int64) (BatchJob, error) {
	if err := e.transition(ctx, id, "cancelled", "running", "paused", "interrupted"); err != nil {
		return BatchJob{}, err
	}
	e.mu.Lock()
	if e.activeID == id && e.cancel != nil {
		e.cancel()
	}
	active := e.activeID == id
	e.mu.Unlock()
	if !active {
		e.finalizeCancelled(ctx, id)
	}
	return e.idx.BatchJob(ctx, id)
}

// RetryFailed resets failed and partial titles to pending and runs the job
// again. Already-satisfied parts are skipped again unless the job forces.
func (e *BatchEngine) RetryFailed(ctx context.Context, id int64) (BatchJob, error) {
	job, err := e.idx.BatchJob(ctx, id)
	if err != nil {
		return BatchJob{}, err
	}
	switch job.Status {
	case "completed", "cancelled", "interrupted", "paused":
	default:
		return BatchJob{}, ErrBatchTransition
	}
	if job.Failed+job.Partial == 0 {
		return BatchJob{}, ErrBatchTransition
	}
	providers, err := e.providers(ctx)
	if err != nil {
		return BatchJob{}, err
	}
	settings, err := e.idx.BatchSettings(ctx)
	if err != nil {
		return BatchJob{}, err
	}
	tx, err := e.idx.db.BeginTx(ctx, nil)
	if err != nil {
		return BatchJob{}, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE metadata_job_items SET status='pending',
	 metadata_ok=0,artwork_ok=0,artwork_stored=0,attempts=0,error_kind='',provider=''
	 WHERE job_id=? AND status IN ('failed','partial')`, id); err != nil {
		return BatchJob{}, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE metadata_jobs SET status='running',error='',
	 finished_ms=0,started_ms=? WHERE id=? AND status IN ('completed','cancelled','interrupted','paused')`,
		time.Now().UnixMilli(), id)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint") {
			return BatchJob{}, ErrBatchBusy
		}
		return BatchJob{}, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return BatchJob{}, ErrBatchTransition
	}
	if err := tx.Commit(); err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint") {
			return BatchJob{}, ErrBatchBusy
		}
		return BatchJob{}, err
	}
	job, err = e.idx.BatchJob(ctx, id)
	if err != nil {
		return BatchJob{}, err
	}
	e.launch(job, providers, settings)
	return job, nil
}

func (e *BatchEngine) finalizeCancelled(ctx context.Context, id int64) {
	_, _ = e.idx.db.ExecContext(ctx,
		"UPDATE metadata_job_items SET status='skipped',updated_ms=? WHERE job_id=? AND status IN ('pending','running')",
		time.Now().UnixMilli(), id)
	_, _ = e.idx.db.ExecContext(ctx,
		"UPDATE metadata_jobs SET finished_ms=? WHERE id=? AND status='cancelled' AND finished_ms=0",
		time.Now().UnixMilli(), id)
}

func (e *BatchEngine) run(ctx context.Context, job BatchJob, providers []BatchProvider, settings BatchSettings) {
	defer e.wg.Done()
	defer func() {
		e.mu.Lock()
		if e.activeID == job.ID {
			e.activeID, e.cancel = 0, nil
		}
		e.mu.Unlock()
	}()
	limiter := &rateLimiter{interval: time.Duration(settings.MinRequestIntervalMS) * time.Millisecond}
	workers := max(1, min(job.Concurrency, 8))
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.worker(ctx, job, providers, settings, limiter)
		}()
	}
	wg.Wait()
	// Finalize from persisted state; pause/close leave the job resumable.
	current, err := e.idx.BatchJob(context.Background(), job.ID)
	if err != nil {
		return
	}
	switch current.Status {
	case "cancelled":
		e.finalizeCancelled(context.Background(), job.ID)
	case "running", "paused":
		if current.Remaining == 0 {
			_, _ = e.idx.db.ExecContext(context.Background(),
				"UPDATE metadata_jobs SET status='completed',finished_ms=?,error='' WHERE id=? AND status IN ('running','paused')",
				time.Now().UnixMilli(), job.ID)
		}
	}
}

func (e *BatchEngine) worker(ctx context.Context, job BatchJob, providers []BatchProvider, settings BatchSettings, limiter *rateLimiter) {
	for {
		if ctx.Err() != nil {
			return
		}
		// Lightweight status probe; the full progress aggregate is only
		// computed for API reads and finalization.
		var status string
		if err := e.idx.db.QueryRowContext(ctx,
			"SELECT status FROM metadata_jobs WHERE id=?", job.ID).Scan(&status); err != nil {
			return
		}
		switch status {
		case "running":
		case "paused":
			var remaining int
			if err := e.idx.db.QueryRowContext(ctx, `SELECT count(*) FROM metadata_job_items
			 WHERE job_id=? AND status IN ('pending','running')`, job.ID).Scan(&remaining); err != nil {
				return
			}
			if remaining == 0 {
				return
			}
			if sleepCtx(ctx, 50*time.Millisecond) != nil {
				return
			}
			continue
		default:
			return
		}
		item, ok, err := e.claim(ctx, job.ID)
		if err != nil {
			return
		}
		if !ok {
			var running int
			if err := e.idx.db.QueryRowContext(ctx, `SELECT count(*) FROM metadata_job_items
			 WHERE job_id=? AND status='running'`, job.ID).Scan(&running); err != nil {
				return
			}
			if running == 0 {
				return // nothing pending and nobody working: run() finalizes
			}
			if sleepCtx(ctx, 20*time.Millisecond) != nil {
				return
			}
			continue
		}
		e.process(ctx, job, item, providers, settings, limiter)
	}
}

func (e *BatchEngine) claim(ctx context.Context, jobID int64) (BatchItem, bool, error) {
	var it BatchItem
	it.JobID = jobID
	err := e.idx.db.QueryRowContext(ctx, `UPDATE metadata_job_items
	 SET status='running',updated_ms=?
	 WHERE job_id=? AND title_id=(SELECT title_id FROM metadata_job_items
	  WHERE job_id=? AND status='pending' ORDER BY title_id LIMIT 1)
	 RETURNING title_id,name`, time.Now().UnixMilli(), jobID, jobID).
		Scan(&it.TitleID, &it.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return it, false, nil
	}
	return it, err == nil, err
}

// call runs one provider request with rate limiting, a per-request timeout
// and retry backoff for transient kinds. It returns the attempt count.
func (e *BatchEngine) call(ctx context.Context, settings BatchSettings, limiter *rateLimiter, fn func(ctx context.Context) error) (int, error) {
	backoff := e.opts.BackoffBase
	for attempt := 1; ; attempt++ {
		if err := limiter.wait(ctx); err != nil {
			return attempt - 1, err
		}
		reqCtx, cancel := context.WithTimeout(ctx,
			time.Duration(settings.RequestTimeoutSeconds)*time.Second)
		err := fn(reqCtx)
		timedOut := reqCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil
		cancel()
		if err == nil {
			return attempt, nil
		}
		if ctx.Err() != nil {
			return attempt, ctx.Err()
		}
		kind := batchErrorKind(err)
		if timedOut {
			kind = "timeout"
		}
		if !batchRetryable(kind) || attempt >= e.opts.MaxAttempts {
			return attempt, &BatchError{Kind: kind}
		}
		if err := sleepCtx(ctx, backoff); err != nil {
			return attempt, err
		}
		backoff = min(backoff*2, 8*time.Second)
	}
}

func (e *BatchEngine) process(ctx context.Context, job BatchJob, item BatchItem, providers []BatchProvider, settings BatchSettings, limiter *rateLimiter) {
	outcome := e.processTitle(ctx, job, item, providers, settings, limiter)
	if ctx.Err() != nil {
		// Cancelled or shutting down mid-title: not a failure. Cancel
		// finalization marks it skipped; shutdown leaves it pending.
		_, _ = e.idx.db.ExecContext(context.Background(),
			"UPDATE metadata_job_items SET status='pending',updated_ms=? WHERE job_id=? AND title_id=? AND status='running'",
			time.Now().UnixMilli(), job.ID, item.TitleID)
		return
	}
	_, _ = e.idx.db.ExecContext(context.Background(), `UPDATE metadata_job_items
	 SET status=?,metadata_ok=?,artwork_ok=?,artwork_stored=?,attempts=?,
	 error_kind=?,provider=?,updated_ms=? WHERE job_id=? AND title_id=?`,
		outcome.Status, outcome.MetadataOK, outcome.ArtworkOK, outcome.ArtworkStored,
		outcome.Attempts, outcome.ErrorKind, outcome.Provider, time.Now().UnixMilli(),
		job.ID, item.TitleID)
}

func (e *BatchEngine) processTitle(ctx context.Context, job BatchJob, item BatchItem, providers []BatchProvider, settings BatchSettings, limiter *rateLimiter) BatchItem {
	out := BatchItem{JobID: job.ID, TitleID: item.TitleID, Name: item.Name}
	wantMetadata := job.Mode == BatchModeAll || job.Mode == BatchModeMetadataOnly || job.Mode == BatchModeSelected
	wantArtwork := job.Mode != BatchModeMetadataOnly

	meta, _, _ := e.idx.TitleMetadata(ctx, item.TitleID)
	metadataPresent := meta.CanonicalTitle != "" || meta.Description != "" || meta.Publisher != ""
	needMetadata := wantMetadata && (job.Force || !metadataPresent)
	out.MetadataOK = wantMetadata && metadataPresent && !needMetadata

	selected := map[string]string{} // kind -> provider of the current selection
	if arts, err := e.idx.ListArtwork(ctx, item.TitleID); err == nil {
		for _, a := range arts {
			if a.Selected {
				selected[a.Kind] = a.Provider
			}
		}
	}
	// A selected image (manual import or operator choice, or the first
	// cached provider image) is protected: without force its kind is not
	// refetched, and even with force the selection itself never changes
	// because StoreArtwork only auto-selects into an empty slot.
	protected := func(kind string) bool {
		_, ok := selected[kind]
		return ok && !job.Force
	}
	coverSatisfied := wantArtwork && protected("cover")
	out.ArtworkOK = coverSatisfied

	if !needMetadata && (!wantArtwork || coverSatisfied) {
		// Nothing to fetch: metadata present (or unwanted) and the cover
		// already selected. Other artwork kinds are opportunistic and do
		// not justify provider traffic on their own in a non-force run.
		out.Status = "skipped"
		if wantMetadata {
			out.MetadataOK = metadataPresent
		}
		return out
	}

	storedKinds := map[string]bool{}
	metadataObtained := false
	attempted := false
	firstKind, firstSerious := "", ""
	noteError := func(kind string) {
		if firstKind == "" {
			firstKind = kind
		}
		if firstSerious == "" && kind != "not_found" {
			firstSerious = kind
		}
	}

	for _, provider := range providers {
		if ctx.Err() != nil {
			break
		}
		if (!needMetadata || metadataObtained) && (!wantArtwork || coverSatisfied) {
			break
		}
		attempted = true
		var found BatchLookup
		attempts, err := e.call(ctx, settings, limiter, func(reqCtx context.Context) error {
			var lookupErr error
			found, lookupErr = provider.Lookup(reqCtx, item.TitleID, item.Name)
			return lookupErr
		})
		out.Attempts += attempts
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			noteError(batchErrorKind(err))
			// Defensive partial semantics: a provider may return usable
			// data alongside an error. Use what arrived, keep the kind.
			if !found.hasMetadata() && len(found.Artwork) == 0 {
				continue
			}
		}
		if needMetadata && !metadataObtained && found.hasMetadata() {
			if _, err := e.idx.SetProviderMetadata(ctx, TitleMetadata{
				TitleID: item.TitleID, CanonicalTitle: found.CanonicalTitle,
				Description: found.Description, Publisher: found.Publisher,
				Developer: found.Developer, ReleaseDate: found.ReleaseDate,
				Region: found.Region, Edition: found.Edition,
				Provider: provider.Name(), ProviderRef: found.ProviderRef,
			}); err == nil {
				metadataObtained = true
				out.MetadataOK = true
				out.Provider = provider.Name()
			}
		}
		if wantArtwork {
			byKind := map[string][]BatchArtworkCandidate{}
			for _, cand := range found.Artwork {
				if validArtworkKind(cand.Kind) && len(byKind[cand.Kind]) < 4 {
					byKind[cand.Kind] = append(byKind[cand.Kind], cand)
				}
			}
			for _, kind := range ArtworkKinds { // cover first
				if job.Mode == BatchModeMissingCovers && kind != "cover" {
					continue
				}
				if storedKinds[kind] || protected(kind) {
					continue
				}
				for _, cand := range byKind[kind] {
					var data []byte
					attempts, err := e.call(ctx, settings, limiter, func(reqCtx context.Context) error {
						var fetchErr error
						data, fetchErr = provider.FetchArtwork(reqCtx, cand)
						return fetchErr
					})
					out.Attempts += attempts
					if err != nil {
						if ctx.Err() != nil {
							break
						}
						noteError(batchErrorKind(err))
						continue
					}
					if _, err := e.idx.StoreArtwork(ctx, item.TitleID, kind,
						provider.Name(), cand.ProviderRef, data); err != nil {
						noteError("invalid_artwork")
						continue
					}
					storedKinds[kind] = true
					out.ArtworkStored++
					out.Provider = provider.Name()
					break
				}
				if ctx.Err() != nil {
					break
				}
			}
			if storedKinds["cover"] {
				coverSatisfied = true
			}
			if out.ArtworkStored > 0 {
				out.ArtworkOK = true
			}
		}
		if found.Partial {
			// A partial provider answer explains a missing part; record it
			// as provider unavailability for that part rather than a clean
			// not-found. Parts that did arrive keep their success flags.
			for _, warning := range found.Warnings {
				switch warning {
				case "title_lookup_failed":
					if needMetadata && !metadataObtained {
						noteError("provider_unavailable")
					}
				case "covers_failed", "catalog_failed", "catalog_backoff":
					if wantArtwork && !coverSatisfied {
						noteError("provider_unavailable")
					}
				}
			}
		}
	}

	metadataPart := !wantMetadata || out.MetadataOK
	artworkPart := !wantArtwork || out.ArtworkOK
	coverMissing := wantArtwork && !coverSatisfied
	switch {
	case !attempted:
		out.Status = "skipped"
	case metadataPart && artworkPart && !coverMissing:
		out.Status = "success"
	case metadataPart && artworkPart && coverMissing && out.ArtworkStored > 0:
		// Some artwork landed but the cover (the primary want) did not.
		out.Status = "partial"
		out.ErrorKind = firstNonEmptyKind(firstSerious, firstKind, "no_artwork")
	case (wantMetadata && out.MetadataOK) || (wantArtwork && out.ArtworkOK):
		out.Status = "partial"
		out.ErrorKind = firstNonEmptyKind(firstSerious, firstKind, partialKind(wantMetadata, out))
	default:
		out.Status = "failed"
		out.ErrorKind = firstNonEmptyKind(firstSerious, firstKind, partialKind(wantMetadata, out))
	}
	if out.Status == "success" || out.Status == "skipped" {
		out.ErrorKind = ""
	}
	return out
}

func partialKind(wantMetadata bool, out BatchItem) string {
	if wantMetadata && !out.MetadataOK {
		return "no_metadata"
	}
	return "no_artwork"
}

func firstNonEmptyKind(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return "provider_unavailable"
}
