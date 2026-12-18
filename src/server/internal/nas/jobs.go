package nas

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"godsend/services/library"
)

// Unified Jobs API (v1.0.0 slice B): one list/summary/control surface
// over scans, artwork batch, title-update check/download and
// conversion/iso-download jobs. All routes sit behind the authenticated
// mux (session cookie; CSRF token + Origin checks on POST are inherited
// from auth.Protect and Server.ServeHTTP, exactly like the per-engine
// job routes). Reads aggregate the persistent job tables via
// library.Index.UnifiedJobs; actions dispatch to the owning engine, so
// transition rules, provider resolution and restart reconciliation stay
// where they already live. Job starts remain on the existing
// per-engine endpoints; this surface only reports (including
// heavy-job counts for resource coordination) and controls.
//
// Contract:
//
//	GET  /api/v1/jobs?type=&status=&limit=
//	     -> 200 {"jobs":[unifiedJob...],"summary":summary}
//	     type:   scan|artwork|tu-check|tu-download|conversion|
//	             iso-download|verification (verification currently
//	             matches nothing: verification runs inline inside
//	             conversion jobs, see library unified_jobs.go)
//	     status: queued|running|paused|completed|failed|cancelled|
//	             interrupted
//	     limit:  1..200, default 50. Active jobs sort first, then
//	             newest first.
//	GET  /api/v1/jobs/summary -> 200 summary
//	POST /api/v1/jobs/{type}/{id}/{action}   body {}
//	     action: pause|resume|cancel|retry-failed
//	     -> 202 unifiedJob (post-action state; scan cancel is async,
//	        so a scan may still read "running" and must be polled)
//	Errors: 400 invalid_request, 404 not_found, 409 busy /
//	invalid_transition / provider_disabled / downloads_unavailable /
//	workspace_unavailable / output_unavailable / route_unavailable /
//	compressatorium_unavailable / insufficient_space,
//	500 catalog_unavailable.

type unifiedJobDTO struct {
	ID         string   `json:"id"` // "type:numericId"
	Type       string   `json:"type"`
	NumericID  int64    `json:"numericId"`
	Title      string   `json:"title"`
	Status     string   `json:"status"`
	Total      int      `json:"total"`
	Done       int      `json:"done"`
	Failed     int      `json:"failed"`
	Skipped    int      `json:"skipped"`
	Partial    int      `json:"partial"`
	Percent    int      `json:"percent"` // 0-100, -1 indeterminate
	BytesDone  int64    `json:"bytesDone"`
	BytesTotal int64    `json:"bytesTotal"`
	SpeedBps   int64    `json:"speedBps"`
	EtaSeconds int64    `json:"etaSeconds"` // -1 unknown, 0 no work left
	Stage      string   `json:"stage"`
	Current    string   `json:"current,omitempty"`
	Error      string   `json:"error,omitempty"`
	CreatedMs  int64    `json:"createdMs"`
	StartedMs  int64    `json:"startedMs"`
	FinishedMs int64    `json:"finishedMs"`
	Actions    []string `json:"actions"` // never null
}

func projectUnifiedJob(job library.UnifiedJob) unifiedJobDTO {
	actions := job.Actions
	if actions == nil {
		actions = []string{}
	}
	return unifiedJobDTO{
		ID: job.ID, Type: job.Type, NumericID: job.NumericID,
		Title: displayText(job.Title), Status: job.Status,
		Total: job.Total, Done: job.Done, Failed: job.Failed,
		Skipped: job.Skipped, Partial: job.Partial, Percent: job.Percent,
		BytesDone: job.BytesDone, BytesTotal: job.BytesTotal,
		SpeedBps: job.SpeedBps, EtaSeconds: job.EtaSeconds,
		Stage: job.Stage, Current: displayText(job.Current),
		Error: job.Error, CreatedMs: job.CreatedMs,
		StartedMs: job.StartedMs, FinishedMs: job.FinishedMs,
		Actions: actions,
	}
}

type unifiedSummaryDTO struct {
	Active                int            `json:"active"` // running+paused
	Queued                int            `json:"queued"`
	Running               int            `json:"running"`
	Paused                int            `json:"paused"`
	Interrupted           int            `json:"interrupted"`
	FailedRecent          int            `json:"failedRecent"`
	FailedRecentWindowHrs int            `json:"failedRecentWindowHours"`
	HeavyActive           int            `json:"heavyActive"`
	Total                 int            `json:"total"`
	ActiveByType          map[string]int `json:"activeByType"`
}

func projectUnifiedSummary(s library.UnifiedJobsSummary) unifiedSummaryDTO {
	return unifiedSummaryDTO{
		Active: s.Active, Queued: s.Queued, Running: s.Running,
		Paused: s.Paused, Interrupted: s.Interrupted,
		FailedRecent:          s.FailedRecent,
		FailedRecentWindowHrs: int(library.UnifiedFailedRecentWindow.Hours()),
		HeavyActive:           s.HeavyActive,
		Total:                 s.Total,
		ActiveByType:          s.ActiveByType,
	}
}

type unifiedJobsAPI struct {
	idx        *library.Index
	scans      *jobs
	batch      *library.BatchEngine
	tu         *library.TitleUpdateEngine
	conversion *library.ConversionEngine
}

func registerUnifiedJobs(mux *http.ServeMux, idx *library.Index, scans *jobs,
	batch *library.BatchEngine, tu *library.TitleUpdateEngine,
	conversion *library.ConversionEngine) {
	api := &unifiedJobsAPI{idx: idx, scans: scans, batch: batch, tu: tu, conversion: conversion}
	mux.HandleFunc("GET /api/v1/jobs", api.list)
	mux.HandleFunc("GET /api/v1/jobs/summary", api.summary)
	mux.HandleFunc("POST /api/v1/jobs/{type}/{id}/{action}", api.action)
}

func (a *unifiedJobsAPI) list(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	filter := library.UnifiedJobFilter{
		Type:   strings.TrimSpace(query.Get("type")),
		Status: strings.TrimSpace(query.Get("status")),
	}
	if raw := strings.TrimSpace(query.Get("limit")); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 200 {
			fail(w, 400, "invalid_request")
			return
		}
		filter.Limit = limit
	}
	jobs, err := a.idx.UnifiedJobs(r.Context(), filter)
	if err != nil {
		unifiedJobError(w, err)
		return
	}
	summary, err := a.idx.UnifiedJobsSummary(r.Context())
	if err != nil {
		unifiedJobError(w, err)
		return
	}
	out := make([]unifiedJobDTO, len(jobs))
	for i, job := range jobs {
		out[i] = projectUnifiedJob(job)
	}
	respond(w, 200, map[string]any{
		"jobs": out, "summary": projectUnifiedSummary(summary),
	})
}

func (a *unifiedJobsAPI) summary(w http.ResponseWriter, r *http.Request) {
	summary, err := a.idx.UnifiedJobsSummary(r.Context())
	if err != nil {
		unifiedJobError(w, err)
		return
	}
	respond(w, 200, projectUnifiedSummary(summary))
}

func (a *unifiedJobsAPI) action(w http.ResponseWriter, r *http.Request) {
	jobType := r.PathValue("type")
	action := r.PathValue("action")
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 || !library.ValidUnifiedJobType(jobType) ||
		!library.ValidUnifiedJobAction(action) {
		fail(w, 400, "invalid_request")
		return
	}
	var body struct{}
	if !decode(w, r, &body) {
		return
	}
	// Existence + kind check first, so e.g. tu-check/{download-id} can
	// never dispatch into the wrong job.
	if _, err := a.idx.UnifiedJob(r.Context(), jobType, id); err != nil {
		unifiedJobError(w, err)
		return
	}
	if err := a.dispatch(r.Context(), jobType, id, action); err != nil {
		unifiedJobError(w, err)
		return
	}
	job, err := a.idx.UnifiedJob(r.Context(), jobType, id)
	if err != nil {
		unifiedJobError(w, err)
		return
	}
	respond(w, 202, projectUnifiedJob(job))
}

// dispatch routes one action to the owning engine. Engines return
// their own transition/busy/provider errors, mapped by
// unifiedJobError. Scans support cancel only; every other scan action
// is an invalid transition.
func (a *unifiedJobsAPI) dispatch(ctx context.Context, jobType string, id int64, action string) error {
	switch jobType {
	case library.UnifiedJobScan:
		if action != library.UnifiedActionCancel {
			return errUnifiedTransition
		}
		if !a.scans.worker.Cancel(id) {
			return errUnifiedTransition
		}
		return nil
	case library.UnifiedJobArtwork:
		var err error
		switch action {
		case library.UnifiedActionPause:
			_, err = a.batch.Pause(ctx, id)
		case library.UnifiedActionResume:
			_, err = a.batch.Resume(ctx, id)
		case library.UnifiedActionCancel:
			_, err = a.batch.Cancel(ctx, id)
		case library.UnifiedActionRetryFailed:
			_, err = a.batch.RetryFailed(ctx, id)
		}
		return err
	case library.UnifiedJobTUCheck, library.UnifiedJobTUDownload:
		var err error
		switch action {
		case library.UnifiedActionPause:
			_, err = a.tu.Pause(ctx, id)
		case library.UnifiedActionResume:
			_, err = a.tu.Resume(ctx, id)
		case library.UnifiedActionCancel:
			_, err = a.tu.Cancel(ctx, id)
		case library.UnifiedActionRetryFailed:
			_, err = a.tu.RetryFailed(ctx, id)
		}
		return err
	case library.UnifiedJobConversion, library.UnifiedJobISODownload:
		var err error
		switch action {
		case library.UnifiedActionPause:
			_, err = a.conversion.Pause(ctx, id)
		case library.UnifiedActionResume:
			_, err = a.conversion.Resume(ctx, id)
		case library.UnifiedActionCancel:
			_, err = a.conversion.Cancel(ctx, id)
		case library.UnifiedActionRetryFailed:
			_, err = a.conversion.RetryFailed(ctx, id)
		}
		return err
	default: // verification: no persistent jobs to control
		return sql.ErrNoRows
	}
}

var errUnifiedTransition = errors.New("nas: unified job cannot do that now")

func unifiedJobError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, sql.ErrNoRows):
		fail(w, 404, "not_found")
	case errors.Is(err, library.ErrUnifiedJobInvalid):
		fail(w, 400, "invalid_request")
	case errors.Is(err, errUnifiedTransition),
		errors.Is(err, library.ErrBatchTransition),
		errors.Is(err, library.ErrTUTransition),
		errors.Is(err, library.ErrConversionTransition):
		fail(w, 409, "invalid_transition")
	case errors.Is(err, library.ErrBusy),
		errors.Is(err, library.ErrBatchBusy),
		errors.Is(err, library.ErrTUBusy),
		errors.Is(err, library.ErrConversionBusy):
		fail(w, 409, "busy")
	case errors.Is(err, library.ErrNoProviders),
		errors.Is(err, library.ErrTUProviderDisabled):
		fail(w, 409, "provider_disabled")
	case errors.Is(err, library.ErrTUDownloadsUnavailable),
		errors.Is(err, library.ErrConversionDownloadsUnavailable):
		fail(w, 409, "downloads_unavailable")
	case errors.Is(err, library.ErrConversionWorkspaceUnavailable):
		fail(w, 409, "workspace_unavailable")
	case errors.Is(err, library.ErrConversionOutputUnavailable):
		fail(w, 409, "output_unavailable")
	case errors.Is(err, library.ErrConversionRouteUnavailable),
		errors.Is(err, library.ErrConversionInvalidRoute):
		fail(w, 409, "route_unavailable")
	case errors.Is(err, library.ErrConversionCompressatorium):
		fail(w, 409, "compressatorium_unavailable")
	case errors.Is(err, library.ErrConversionOutputConflict):
		fail(w, 409, "output_conflict")
	case errors.Is(err, library.ErrConversionSourceUnavailable):
		fail(w, 409, "source_unavailable")
	case errors.Is(err, library.ErrTUInsufficientSpace),
		errors.Is(err, library.ErrConversionInsufficientSpace):
		fail(w, 409, "insufficient_space")
	case errors.Is(err, library.ErrBatchInvalid),
		errors.Is(err, library.ErrTUInvalid),
		errors.Is(err, library.ErrConversionInvalid):
		fail(w, 400, "invalid_request")
	default:
		fail(w, 500, "catalog_unavailable")
	}
}
