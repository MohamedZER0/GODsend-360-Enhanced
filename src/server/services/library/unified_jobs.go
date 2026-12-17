package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Unified Jobs (v1.0.0 slice B): a read-only aggregation over every
// persistent job table — scan_jobs, metadata_jobs (artwork/metadata
// batch), title_update_jobs (check/download) and conversion_jobs
// (conversion and, when present, iso-download acquisition) — so the NAS
// can present one Jobs page instead of four. This file writes nothing;
// job control stays with the owning engines (BatchEngine,
// TitleUpdateEngine, ConversionEngine, Jobs for scans), which also own
// restart reconciliation: a job a previous process left running is
// flipped to "interrupted" by its engine at startup, and the unified
// view reports that state honestly rather than hiding or reviving it.
//
// Verification has no persistent job table: library.Verify is a
// synchronous, manifest-driven check and conversion verification runs
// inline per item (conversion_jobs.verify). Conversion jobs therefore
// keep type "conversion" and surface verification through Stage
// ("verifying" once a verify-enabled running job has accounted for all
// of its bytes; "converting" before that). The "verification" type is
// accepted by filters for forward compatibility and currently matches
// no jobs. Stage is derived from status/kind/notes-era columns only —
// it deliberately does not depend on any per-item stage column, so it
// keeps working across schema revisions that add one.
//
// Resource coordination: each engine already enforces one active
// (running/paused) job of its own kind, and scans are exclusive via the
// scan lock, but heavy jobs of different kinds (e.g. a conversion and a
// title-update download) may run concurrently today. The unified layer
// does not add cross-engine locking — starting jobs happens through the
// existing endpoints — it exposes active/heavy counts in the summary so
// the UI can warn before starting more heavy work.

const (
	UnifiedJobScan         = "scan"
	UnifiedJobArtwork      = "artwork"
	UnifiedJobTUCheck      = "tu-check"
	UnifiedJobTUDownload   = "tu-download"
	UnifiedJobConversion   = "conversion"
	UnifiedJobISODownload  = "iso-download"
	UnifiedJobVerification = "verification"
)

const (
	UnifiedStatusQueued      = "queued"
	UnifiedStatusRunning     = "running"
	UnifiedStatusPaused      = "paused"
	UnifiedStatusCompleted   = "completed"
	UnifiedStatusFailed      = "failed"
	UnifiedStatusCancelled   = "cancelled"
	UnifiedStatusInterrupted = "interrupted"
)

// Unified job actions, dispatched by the NAS layer to the owning engine.
const (
	UnifiedActionPause       = "pause"
	UnifiedActionResume      = "resume"
	UnifiedActionCancel      = "cancel"
	UnifiedActionRetryFailed = "retry-failed"
)

var ErrUnifiedJobInvalid = errors.New("library: invalid unified job request")

// UnifiedFailedRecentWindow bounds the summary's recent-failure count.
const UnifiedFailedRecentWindow = 24 * time.Hour

// UnifiedJob is one job from any engine, normalized for display. ID is
// "type:numericId" (numeric IDs are only unique within their table).
// Percent is 0-100, or -1 when indeterminate (e.g. a running scan).
// EtaSeconds is -1 when unknown and 0 when no work remains. Actions
// lists the controls valid for the job's current state; it is never nil.
type UnifiedJob struct {
	ID         string
	Type       string
	NumericID  int64
	Title      string
	Status     string
	Total      int
	Done       int // terminal items (success+partial+failed+skipped)
	Failed     int
	Skipped    int
	Partial    int // artwork batch only; 0 elsewhere
	Percent    int
	BytesDone  int64
	BytesTotal int64
	SpeedBps   int64
	EtaSeconds int64
	Stage      string
	Current    string // running item name when known, else ""
	Error      string // sanitized kind, as stored by the owning engine
	CreatedMs  int64
	StartedMs  int64
	FinishedMs int64
	Actions    []string
}

// UnifiedJobFilter selects jobs by normalized type and/or status.
// Limit defaults to 50 and is capped at 200.
type UnifiedJobFilter struct {
	Type   string
	Status string
	Limit  int
}

// UnifiedJobsSummary counts jobs across all engines. Active is
// running+paused; Queued is reported separately (no engine queues jobs
// today — each starts immediately or is refused busy — but the state is
// normalized if one ever does). HeavyActive counts running/paused jobs
// that saturate disk/network/CPU (scan, conversion, iso-download,
// tu-download) for resource-coordination warnings. ActiveByType counts
// running+paused per type and always contains every type key.
type UnifiedJobsSummary struct {
	Active       int
	Queued       int
	Running      int
	Paused       int
	Interrupted  int
	FailedRecent int
	HeavyActive  int
	Total        int
	ActiveByType map[string]int
}

var unifiedTypes = []string{
	UnifiedJobScan, UnifiedJobArtwork, UnifiedJobTUCheck, UnifiedJobTUDownload,
	UnifiedJobConversion, UnifiedJobISODownload, UnifiedJobVerification,
}

func ValidUnifiedJobType(t string) bool {
	for _, known := range unifiedTypes {
		if t == known {
			return true
		}
	}
	return false
}

func ValidUnifiedJobStatus(s string) bool {
	switch s {
	case UnifiedStatusQueued, UnifiedStatusRunning, UnifiedStatusPaused,
		UnifiedStatusCompleted, UnifiedStatusFailed, UnifiedStatusCancelled,
		UnifiedStatusInterrupted:
		return true
	}
	return false
}

func ValidUnifiedJobAction(a string) bool {
	switch a {
	case UnifiedActionPause, UnifiedActionResume, UnifiedActionCancel, UnifiedActionRetryFailed:
		return true
	}
	return false
}

// normalizeUnifiedStatus maps each engine's stored vocabulary onto the
// unified set. Scans store the US spelling "canceled"; item-era
// "pending" becomes "queued". Unknown values are reported as failed
// rather than passed through, so the UI never renders a state it does
// not understand; the stored error kind is preserved alongside.
func normalizeUnifiedStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "queued", "pending":
		return UnifiedStatusQueued
	case "running":
		return UnifiedStatusRunning
	case "paused":
		return UnifiedStatusPaused
	case "completed", "complete", "success", "succeeded":
		return UnifiedStatusCompleted
	case "cancelled", "canceled":
		return UnifiedStatusCancelled
	case "interrupted":
		return UnifiedStatusInterrupted
	default: // "failed" and anything unrecognized
		return UnifiedStatusFailed
	}
}

// rawUnifiedStatuses lists stored spellings that normalize to status,
// for pushing the status filter into SQL.
func rawUnifiedStatuses(status string) []string {
	switch status {
	case UnifiedStatusQueued:
		return []string{"queued", "pending"}
	case UnifiedStatusCancelled:
		return []string{"cancelled", "canceled"}
	case UnifiedStatusCompleted:
		return []string{"completed", "complete", "success", "succeeded"}
	case UnifiedStatusFailed:
		// Everything not in a known bucket normalizes to failed; the
		// caller must not push this one into SQL as an IN list.
		return nil
	default:
		return []string{status}
	}
}

func unifiedActive(status string) bool {
	return status == UnifiedStatusRunning || status == UnifiedStatusPaused ||
		status == UnifiedStatusQueued
}

func unifiedHeavy(jobType string) bool {
	switch jobType {
	case UnifiedJobScan, UnifiedJobConversion, UnifiedJobISODownload, UnifiedJobTUDownload:
		return true
	}
	return false
}

// unifiedActions derives the controls the owning engine will accept for
// this job right now, mirroring each engine's transition rules:
//   - scans only support cancel while running (a rescan is a new job);
//   - batch/TU/conversion pause from running, resume from
//     paused/interrupted, cancel from running/paused/interrupted;
//   - retry-failed needs failed items (batch also counts partial) and
//     a state the engine accepts: batch refuses retry from "failed"
//     (its jobs complete with failed items instead), TU/conversion
//     accept it.
func unifiedActions(j UnifiedJob) []string {
	actions := []string{}
	if j.Type == UnifiedJobScan {
		if j.Status == UnifiedStatusRunning {
			actions = append(actions, UnifiedActionCancel)
		}
		return actions
	}
	retryable := j.Failed > 0 || (j.Type == UnifiedJobArtwork && j.Partial > 0)
	switch j.Status {
	case UnifiedStatusRunning:
		actions = append(actions, UnifiedActionPause, UnifiedActionCancel)
	case UnifiedStatusPaused, UnifiedStatusInterrupted:
		actions = append(actions, UnifiedActionResume, UnifiedActionCancel)
		if retryable {
			actions = append(actions, UnifiedActionRetryFailed)
		}
	case UnifiedStatusCompleted, UnifiedStatusCancelled:
		if retryable {
			actions = append(actions, UnifiedActionRetryFailed)
		}
	case UnifiedStatusFailed:
		if retryable && j.Type != UnifiedJobArtwork {
			actions = append(actions, UnifiedActionRetryFailed)
		}
	}
	return actions
}

// unifiedStage derives a display stage. Non-running jobs report their
// status; running jobs report what they are doing.
func unifiedStage(j UnifiedJob, verify bool) string {
	if j.Status != UnifiedStatusRunning {
		return j.Status
	}
	switch j.Type {
	case UnifiedJobScan:
		return "scanning"
	case UnifiedJobArtwork:
		return "fetching"
	case UnifiedJobTUCheck:
		return "checking"
	case UnifiedJobTUDownload, UnifiedJobISODownload:
		return "downloading"
	case UnifiedJobConversion:
		// Verification runs inline after each item converts; once a
		// verify-enabled job has accounted for all bytes, the remaining
		// work is verification/publication of the final item(s).
		if verify && j.BytesTotal > 0 && j.BytesDone >= j.BytesTotal {
			return "verifying"
		}
		return "converting"
	default:
		return "running"
	}
}

// finalizeUnifiedJob fills derived fields shared by every source.
func finalizeUnifiedJob(j *UnifiedJob, verify bool, nowMs int64) {
	j.ID = fmt.Sprintf("%s:%d", j.Type, j.NumericID)
	j.Status = normalizeUnifiedStatus(j.Status)
	if j.Total < 0 {
		j.Total = 0
	}
	if j.Done > j.Total && j.Total > 0 {
		j.Done = j.Total
	}
	j.Stage = unifiedStage(*j, verify)
	j.Actions = unifiedActions(*j)
	j.Percent = unifiedPercent(*j)
	j.EtaSeconds = unifiedEta(*j, nowMs)
	if j.Status != UnifiedStatusRunning {
		j.SpeedBps = 0
	}
}

func unifiedPercent(j UnifiedJob) int {
	if j.Status == UnifiedStatusCompleted {
		return 100
	}
	// Byte progress for transfer/conversion jobs when sizes are known;
	// item progress otherwise. Scans have no known total.
	if j.BytesTotal > 0 && j.Type != UnifiedJobArtwork && j.Type != UnifiedJobTUCheck {
		return min(max(int(j.BytesDone*100/j.BytesTotal), 0), 100)
	}
	if j.Total > 0 {
		return min(max(j.Done*100/j.Total, 0), 100)
	}
	return -1
}

func unifiedEta(j UnifiedJob, nowMs int64) int64 {
	if j.Status != UnifiedStatusRunning {
		if j.Total > 0 && j.Done >= j.Total {
			return 0
		}
		return -1
	}
	if j.Total > 0 && j.Done >= j.Total {
		return 0
	}
	if j.SpeedBps > 0 && j.BytesTotal > j.BytesDone {
		return (j.BytesTotal - j.BytesDone + j.SpeedBps - 1) / j.SpeedBps
	}
	// Item-rate estimate for jobs without byte progress (artwork,
	// TU checks): elapsed time per finished item, times the remainder.
	if j.Total > j.Done && j.Done > 0 && j.StartedMs > 0 && nowMs > j.StartedMs {
		elapsed := nowMs - j.StartedMs
		return elapsed * int64(j.Total-j.Done) / int64(j.Done) / 1000
	}
	return -1
}

// statusPredicate builds an optional SQL status filter for one table.
// Failed is filtered in Go (it also catches unknown stored values), so
// its fetch limit is widened by the caller.
func statusPredicate(column, status string) (string, []any) {
	if status == "" {
		return "", nil
	}
	raw := rawUnifiedStatuses(status)
	if raw == nil {
		return "", nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(raw)), ",")
	args := make([]any, len(raw))
	for i, s := range raw {
		args[i] = s
	}
	return " AND " + column + " IN (" + placeholders + ")", args
}

const unifiedActiveOrder = `CASE WHEN %s IN ('running','paused','queued','pending') THEN 0 ELSE 1 END`

// UnifiedJobs returns jobs from every engine, active (queued/running/
// paused) first, then newest first, after applying the filter.
func (i *Index) UnifiedJobs(ctx context.Context, filter UnifiedJobFilter) ([]UnifiedJob, error) {
	if filter.Type != "" && !ValidUnifiedJobType(filter.Type) {
		return nil, ErrUnifiedJobInvalid
	}
	if filter.Status != "" && !ValidUnifiedJobStatus(filter.Status) {
		return nil, ErrUnifiedJobInvalid
	}
	limit := filter.Limit
	if limit < 1 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	// Per-source fetch: enough rows that the merged top-limit is exact
	// under the active-first ordering. The failed filter is applied in
	// Go, so fetch wider there.
	fetch := limit
	if filter.Status == UnifiedStatusFailed {
		fetch = limit * 4
	}
	nowMs := time.Now().UnixMilli()
	jobs := []UnifiedJob{}
	sources := []struct {
		types []string
		load  func(context.Context, string, int, int64, ...int64) ([]UnifiedJob, error)
	}{
		{[]string{UnifiedJobScan}, i.unifiedScanJobs},
		{[]string{UnifiedJobArtwork}, i.unifiedArtworkJobs},
		{[]string{UnifiedJobTUCheck, UnifiedJobTUDownload}, i.unifiedTUJobs},
		{[]string{UnifiedJobConversion, UnifiedJobISODownload}, i.unifiedConversionJobs},
	}
	for _, source := range sources {
		if filter.Type != "" && !containsString(source.types, filter.Type) {
			continue
		}
		loaded, err := source.load(ctx, filter.Status, fetch, nowMs)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, loaded...)
	}
	filtered := jobs[:0]
	for _, job := range jobs {
		if filter.Type != "" && job.Type != filter.Type {
			continue
		}
		if filter.Status != "" && job.Status != filter.Status {
			continue
		}
		filtered = append(filtered, job)
	}
	sortUnifiedJobs(filtered)
	if len(filtered) > limit {
		filtered = filtered[:limit]
	}
	return filtered, nil
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func sortUnifiedJobs(jobs []UnifiedJob) {
	sort.SliceStable(jobs, func(a, b int) bool {
		ja, jb := jobs[a], jobs[b]
		if unifiedActive(ja.Status) != unifiedActive(jb.Status) {
			return unifiedActive(ja.Status)
		}
		if ja.CreatedMs != jb.CreatedMs {
			return ja.CreatedMs > jb.CreatedMs
		}
		if ja.Type != jb.Type {
			return ja.Type < jb.Type
		}
		return ja.NumericID > jb.NumericID
	})
}

// UnifiedJob returns one job by type and numeric ID, or sql.ErrNoRows
// when no such job exists (including a kind mismatch, e.g. asking for
// a tu-check job whose row is a download).
func (i *Index) UnifiedJob(ctx context.Context, jobType string, id int64) (UnifiedJob, error) {
	if !ValidUnifiedJobType(jobType) || id < 1 {
		return UnifiedJob{}, ErrUnifiedJobInvalid
	}
	nowMs := time.Now().UnixMilli()
	var (
		jobs []UnifiedJob
		err  error
	)
	switch jobType {
	case UnifiedJobScan:
		jobs, err = i.unifiedScanJobs(ctx, "", 0, nowMs, id)
	case UnifiedJobArtwork:
		jobs, err = i.unifiedArtworkJobs(ctx, "", 0, nowMs, id)
	case UnifiedJobTUCheck, UnifiedJobTUDownload:
		jobs, err = i.unifiedTUJobs(ctx, "", 0, nowMs, id)
	case UnifiedJobConversion, UnifiedJobISODownload:
		jobs, err = i.unifiedConversionJobs(ctx, "", 0, nowMs, id)
	default: // verification: no persistent jobs
		return UnifiedJob{}, sql.ErrNoRows
	}
	if err != nil {
		return UnifiedJob{}, err
	}
	for _, job := range jobs {
		if job.Type == jobType && job.NumericID == id {
			return job, nil
		}
	}
	return UnifiedJob{}, sql.ErrNoRows
}

// UnifiedJobsSummary counts every job row across the four tables.
func (i *Index) UnifiedJobsSummary(ctx context.Context) (UnifiedJobsSummary, error) {
	summary := UnifiedJobsSummary{ActiveByType: map[string]int{}}
	for _, t := range unifiedTypes {
		summary.ActiveByType[t] = 0
	}
	cutoff := time.Now().Add(-UnifiedFailedRecentWindow).UnixMilli()
	// One grouped count per table; kind splits TU/conversion rows into
	// their unified types. Timestamps: scans only have started_ms.
	queries := []struct {
		query string
		args  []any
		typ   func(kind string) string
	}{
		{`SELECT '',status,count(*),
		   coalesce(sum(CASE WHEN started_ms>=? THEN 1 ELSE 0 END),0)
		   FROM scan_jobs GROUP BY status`, []any{cutoff},
			func(string) string { return UnifiedJobScan }},
		{`SELECT '',status,count(*),
		   coalesce(sum(CASE WHEN coalesce(nullif(finished_ms,0),created_ms)>=? THEN 1 ELSE 0 END),0)
		   FROM metadata_jobs GROUP BY status`, []any{cutoff},
			func(string) string { return UnifiedJobArtwork }},
		{`SELECT kind,status,count(*),
		   coalesce(sum(CASE WHEN coalesce(nullif(finished_ms,0),created_ms)>=? THEN 1 ELSE 0 END),0)
		   FROM title_update_jobs GROUP BY kind,status`, []any{cutoff},
			func(kind string) string {
				if kind == "download" {
					return UnifiedJobTUDownload
				}
				return UnifiedJobTUCheck
			}},
		{`SELECT kind,status,count(*),
		   coalesce(sum(CASE WHEN coalesce(nullif(finished_ms,0),created_ms)>=? THEN 1 ELSE 0 END),0)
		   FROM conversion_jobs GROUP BY kind,status`, []any{cutoff},
			func(kind string) string {
				if kind == UnifiedJobISODownload {
					return UnifiedJobISODownload
				}
				return UnifiedJobConversion
			}},
	}
	for _, q := range queries {
		rows, err := i.db.QueryContext(ctx, q.query, q.args...)
		if err != nil {
			return UnifiedJobsSummary{}, err
		}
		for rows.Next() {
			var kind, rawStatus string
			var count, recent int
			if err := rows.Scan(&kind, &rawStatus, &count, &recent); err != nil {
				rows.Close()
				return UnifiedJobsSummary{}, err
			}
			jobType := q.typ(kind)
			status := normalizeUnifiedStatus(rawStatus)
			summary.Total += count
			switch status {
			case UnifiedStatusQueued:
				summary.Queued += count
			case UnifiedStatusRunning:
				summary.Running += count
			case UnifiedStatusPaused:
				summary.Paused += count
			case UnifiedStatusInterrupted:
				summary.Interrupted += count
			case UnifiedStatusFailed:
				summary.FailedRecent += recent
			}
			if status == UnifiedStatusRunning || status == UnifiedStatusPaused {
				summary.Active += count
				summary.ActiveByType[jobType] += count
				if unifiedHeavy(jobType) {
					summary.HeavyActive += count
				}
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return UnifiedJobsSummary{}, err
		}
		rows.Close()
	}
	return summary, nil
}

// ---- Per-table loaders -----------------------------------------------------
// Each loader takes an optional status filter, a fetch limit (0 = the
// single-ID lookup form, where onlyID is set) and returns normalized
// jobs ordered active-first/newest-first within its table.

func (i *Index) unifiedScanJobs(ctx context.Context, status string, limit int, nowMs int64, onlyID ...int64) ([]UnifiedJob, error) {
	where := "WHERE 1=1"
	args := []any{}
	if len(onlyID) > 0 {
		where += " AND id=?"
		args = append(args, onlyID[0])
	}
	predicate, pargs := statusPredicate("status", status)
	where += predicate
	args = append(args, pargs...)
	query := `SELECT id,full,status,started_ms,duration_ms,seen,error FROM scan_jobs ` + where +
		` ORDER BY ` + fmt.Sprintf(unifiedActiveOrder, "status") + `,started_ms DESC,id DESC`
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := i.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	jobs := []UnifiedJob{}
	for rows.Next() {
		var job UnifiedJob
		var full bool
		var durationMs int64
		if err := rows.Scan(&job.NumericID, &full, &job.Status, &job.StartedMs,
			&durationMs, &job.Done, &job.Error); err != nil {
			return nil, err
		}
		job.Type = UnifiedJobScan
		job.Title = "Library scan"
		if full {
			job.Title = "Full library scan"
		}
		// Scans have no created/finished columns or known total: the
		// row is created at start, finishes after duration_ms, and
		// Done counts packages seen so far.
		job.CreatedMs = job.StartedMs
		if normalizeUnifiedStatus(job.Status) != UnifiedStatusRunning && durationMs > 0 {
			job.FinishedMs = job.StartedMs + durationMs
		}
		finalizeUnifiedJob(&job, false, nowMs)
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

func (i *Index) unifiedArtworkJobs(ctx context.Context, status string, limit int, nowMs int64, onlyID ...int64) ([]UnifiedJob, error) {
	where := "WHERE 1=1"
	args := []any{}
	if len(onlyID) > 0 {
		where += " AND j.id=?"
		args = append(args, onlyID[0])
	}
	predicate, pargs := statusPredicate("j.status", status)
	where += predicate
	args = append(args, pargs...)
	query := `SELECT j.id,j.mode,j.status,j.total,j.created_ms,j.started_ms,j.finished_ms,j.error,
	 coalesce(sum(i.status='success'),0),coalesce(sum(i.status='partial'),0),
	 coalesce(sum(i.status='failed'),0),coalesce(sum(i.status='skipped'),0),
	 coalesce((SELECT name FROM metadata_job_items r WHERE r.job_id=j.id AND r.status='running' ORDER BY r.title_id LIMIT 1),'')
	 FROM metadata_jobs j LEFT JOIN metadata_job_items i ON i.job_id=j.id ` + where +
		` GROUP BY j.id ORDER BY ` + fmt.Sprintf(unifiedActiveOrder, "j.status") + `,j.created_ms DESC,j.id DESC`
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := i.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	jobs := []UnifiedJob{}
	for rows.Next() {
		var job UnifiedJob
		var mode string
		var success int
		if err := rows.Scan(&job.NumericID, &mode, &job.Status, &job.Total,
			&job.CreatedMs, &job.StartedMs, &job.FinishedMs, &job.Error,
			&success, &job.Partial, &job.Failed, &job.Skipped, &job.Current); err != nil {
			return nil, err
		}
		job.Type = UnifiedJobArtwork
		job.Title = artworkJobTitle(mode)
		job.Done = success + job.Partial + job.Failed + job.Skipped
		finalizeUnifiedJob(&job, false, nowMs)
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

func artworkJobTitle(mode string) string {
	switch mode {
	case BatchModeAll:
		return "Metadata & artwork refresh"
	case BatchModeMissingCovers:
		return "Missing covers"
	case BatchModeMetadataOnly:
		return "Metadata refresh"
	case BatchModeArtworkOnly:
		return "Artwork refresh"
	case BatchModeSelected:
		return "Selected titles refresh"
	default:
		return "Metadata & artwork job"
	}
}

func (i *Index) unifiedTUJobs(ctx context.Context, status string, limit int, nowMs int64, onlyID ...int64) ([]UnifiedJob, error) {
	where := "WHERE 1=1"
	args := []any{}
	if len(onlyID) > 0 {
		where += " AND j.id=?"
		args = append(args, onlyID[0])
	}
	predicate, pargs := statusPredicate("j.status", status)
	where += predicate
	args = append(args, pargs...)
	query := `SELECT j.id,j.kind,j.status,j.total,j.created_ms,j.started_ms,j.finished_ms,j.error,
	 coalesce(sum(i.status='success'),0),coalesce(sum(i.status='failed'),0),
	 coalesce(sum(i.status='skipped'),0),coalesce(sum(i.bytes_done),0),
	 coalesce(sum(i.bytes_total),0),
	 coalesce(sum(CASE WHEN i.status='running' THEN i.speed_bps ELSE 0 END),0)
	 FROM title_update_jobs j LEFT JOIN title_update_job_items i ON i.job_id=j.id ` + where +
		` GROUP BY j.id ORDER BY ` + fmt.Sprintf(unifiedActiveOrder, "j.status") + `,j.created_ms DESC,j.id DESC`
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := i.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	jobs := []UnifiedJob{}
	for rows.Next() {
		var job UnifiedJob
		var kind string
		var success int
		if err := rows.Scan(&job.NumericID, &kind, &job.Status, &job.Total,
			&job.CreatedMs, &job.StartedMs, &job.FinishedMs, &job.Error,
			&success, &job.Failed, &job.Skipped, &job.BytesDone, &job.BytesTotal,
			&job.SpeedBps); err != nil {
			return nil, err
		}
		if kind == "download" {
			job.Type = UnifiedJobTUDownload
			job.Title = "Title update download"
		} else {
			job.Type = UnifiedJobTUCheck
			job.Title = "Title update check"
			// Checks carry no meaningful byte progress.
			job.BytesDone, job.BytesTotal, job.SpeedBps = 0, 0, 0
		}
		job.Done = success + job.Failed + job.Skipped
		finalizeUnifiedJob(&job, false, nowMs)
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

func (i *Index) unifiedConversionJobs(ctx context.Context, status string, limit int, nowMs int64, onlyID ...int64) ([]UnifiedJob, error) {
	where := "WHERE 1=1"
	args := []any{}
	if len(onlyID) > 0 {
		where += " AND j.id=?"
		args = append(args, onlyID[0])
	}
	predicate, pargs := statusPredicate("j.status", status)
	where += predicate
	args = append(args, pargs...)
	// Only long-standing columns are selected (no per-item stage/provider
	// columns), so this keeps working before and after schema revisions
	// that add them.
	query := `SELECT j.id,j.kind,j.route,j.status,j.verify,j.total,j.created_ms,j.started_ms,j.finished_ms,j.error,
	 coalesce(sum(i.status='completed'),0),coalesce(sum(i.status='failed'),0),
	 coalesce(sum(i.status='skipped'),0),coalesce(sum(i.bytes_done),0),
	 coalesce(sum(i.bytes_total),0),
	 coalesce(sum(CASE WHEN i.status='running' THEN i.speed_bps ELSE 0 END),0),
	 coalesce((SELECT name FROM conversion_job_items r WHERE r.job_id=j.id AND r.status='running' ORDER BY r.id LIMIT 1),'')
	 FROM conversion_jobs j LEFT JOIN conversion_job_items i ON i.job_id=j.id ` + where +
		` GROUP BY j.id ORDER BY ` + fmt.Sprintf(unifiedActiveOrder, "j.status") + `,j.created_ms DESC,j.id DESC`
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := i.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	jobs := []UnifiedJob{}
	for rows.Next() {
		var job UnifiedJob
		var kind, route string
		var verify bool
		var completed int
		if err := rows.Scan(&job.NumericID, &kind, &route, &job.Status, &verify, &job.Total,
			&job.CreatedMs, &job.StartedMs, &job.FinishedMs, &job.Error,
			&completed, &job.Failed, &job.Skipped, &job.BytesDone, &job.BytesTotal,
			&job.SpeedBps, &job.Current); err != nil {
			return nil, err
		}
		if kind == UnifiedJobISODownload {
			job.Type = UnifiedJobISODownload
			job.Title = "Original ISO download"
		} else {
			job.Type = UnifiedJobConversion
			job.Title = conversionJobTitle(route)
		}
		job.Done = completed + job.Failed + job.Skipped
		finalizeUnifiedJob(&job, verify, nowMs)
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

func conversionJobTitle(route string) string {
	// "god-to-iso" -> "Conversion: GOD to ISO". Unknown/future routes
	// are shown upper-cased rather than hidden.
	parts := strings.Split(route, "-to-")
	if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
		return "Conversion: " + strings.ToUpper(parts[0]) + " to " + strings.ToUpper(parts[1])
	}
	if route != "" {
		return "Conversion: " + route
	}
	return "Conversion"
}
