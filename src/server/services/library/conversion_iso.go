package library

// Original ISO acquisition from the Internet Archive (v1.0.0).
//
// A SEPARATE operator allowlist (conversion settings) authorizes
// this; the title-update allowlist does not. Only allowlisted items
// are contacted, no credentials are sent, and restricted/private
// files are skipped by the client. Owning a game is not
// authorization to download it: operators must only allowlist items
// they are authorized to obtain. Downloads publish to
// /output/originals as iso-original, never overwriting.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ISOCandidate is one discovered original-ISO candidate.
type ISOCandidate struct {
	ID           int64
	TitleID      string
	MediaID      string
	Edition      string
	Region       string
	Disc         int
	Discs        int
	Provider     string
	ProviderRef  string
	Name         string
	Size         int64
	SHA256       string
	TrustedHash  bool
	MatchStatus  string // matched|title_match|unmatched|unknown_identity|already_have_original|downloaded
	DiscoveredMS int64
}

// ISOArchiveClient is the narrow provider surface (metadata adapter).
type ISOArchiveClient interface {
	Discover(ctx context.Context) ([]ISOCandidate, error)
	Fetch(ctx context.Context, ref string, maxBytes int64, w io.Writer, progress func(done, total int64)) (int64, string, error)
}

const isoOwnershipWarning = "Owning a game is not authorization to download it. Only download original ISOs from items you are authorized to obtain."

// DiscoverISOCandidates queries allowlisted items, upserts candidates
// and computes match status against the library/outputs.
func (e *ConversionEngine) DiscoverISOCandidates(ctx context.Context) ([]ISOCandidate, error) {
	settings, err := e.idx.ConversionSettings(ctx)
	if err != nil {
		return nil, err
	}
	if !settings.ISOArchiveEnabled || len(settings.ISOArchiveItems) == 0 {
		return nil, ErrConversionRouteUnavailable
	}
	if e.opts.ISOArchiveResolve == nil {
		return nil, ErrConversionRouteUnavailable
	}
	client, err := e.opts.ISOArchiveResolve(ctx)
	if err != nil || client == nil {
		return nil, ErrConversionRouteUnavailable
	}
	found, err := client.Discover(ctx)
	if err != nil {
		return nil, err
	}
	now := tuNowMS()
	for _, cand := range found {
		if cand.Provider == "" {
			cand.Provider = "internet-archive"
		}
		if _, err := e.idx.db.ExecContext(ctx, `INSERT INTO iso_candidates
		 (title_id,media_id,edition,region,disc,discs,provider,provider_ref,name,size,sha256,trusted_hash,discovered_ms)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)
		 ON CONFLICT(provider,provider_ref) DO UPDATE SET title_id=excluded.title_id,
		 media_id=excluded.media_id,edition=excluded.edition,region=excluded.region,
		 disc=excluded.disc,discs=excluded.discs,name=excluded.name,size=excluded.size,
		 sha256=excluded.sha256,trusted_hash=excluded.trusted_hash,discovered_ms=excluded.discovered_ms`,
			cand.TitleID, cand.MediaID, cand.Edition, cand.Region, cand.Disc, cand.Discs,
			cand.Provider, cand.ProviderRef, cand.Name, cand.Size, cand.SHA256,
			cand.TrustedHash, now); err != nil {
			return nil, err
		}
	}
	return e.ISOCandidates(ctx)
}

// ISOCandidates lists stored candidates with freshly computed match
// status (downloaded status is preserved).
func (e *ConversionEngine) ISOCandidates(ctx context.Context) ([]ISOCandidate, error) {
	rows, err := e.idx.db.QueryContext(ctx, `SELECT id,title_id,media_id,edition,region,disc,discs,
	 provider,provider_ref,name,size,sha256,trusted_hash,match_status,discovered_ms
	 FROM iso_candidates ORDER BY title_id,name,id LIMIT 1000`)
	if err != nil {
		return nil, err
	}
	out := []ISOCandidate{}
	for rows.Next() {
		var c ISOCandidate
		if err := rows.Scan(&c.ID, &c.TitleID, &c.MediaID, &c.Edition, &c.Region,
			&c.Disc, &c.Discs, &c.Provider, &c.ProviderRef, &c.Name, &c.Size,
			&c.SHA256, &c.TrustedHash, &c.MatchStatus, &c.DiscoveredMS); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sources, _ := e.Sources(ctx, "", "")
	outputs, _ := e.queryOutputs(ctx, "WHERE format=?", []any{string(FormatISOOriginal)}, 5000)
	for n := range out {
		if out[n].MatchStatus == "downloaded" {
			continue
		}
		out[n].MatchStatus = isoMatchStatus(out[n], sources, outputs)
		_, _ = e.idx.db.ExecContext(ctx,
			"UPDATE iso_candidates SET match_status=? WHERE id=?", out[n].MatchStatus, out[n].ID)
	}
	return out, nil
}

func isoMatchStatus(c ISOCandidate, sources []ConversionSourceInfo, outputs []ConversionOutput) string {
	for _, o := range outputs {
		if o.State != "present" {
			continue
		}
		if c.SHA256 != "" && strings.EqualFold(c.SHA256, o.SHA256) {
			return "already_have_original"
		}
		if c.TitleID != "" && o.TitleID == c.TitleID &&
			(c.MediaID == "" || o.MediaID == "" || o.MediaID == c.MediaID) &&
			(c.Disc == 0 || o.Disc == 0 || o.Disc == c.Disc) {
			return "already_have_original"
		}
	}
	if c.TitleID == "" {
		return "unknown_identity"
	}
	titleMatch := false
	for _, s := range sources {
		if s.TitleID != c.TitleID {
			continue
		}
		titleMatch = true
		if c.MediaID != "" && s.MediaID == c.MediaID {
			if (c.Edition == "" || s.Edition == "" || strings.EqualFold(c.Edition, s.Edition)) &&
				(c.Region == "" || s.Edition == "" || strings.Contains(strings.ToLower(s.Edition), strings.ToLower(c.Region))) {
				return "matched"
			}
			return "title_match"
		}
		if c.MediaID == "" {
			return "title_match"
		}
	}
	if titleMatch {
		return "title_match"
	}
	return "unmatched"
}

func (e *ConversionEngine) isoCandidateByID(ctx context.Context, id int64) (ISOCandidate, error) {
	cands, err := e.ISOCandidates(ctx)
	if err != nil {
		return ISOCandidate{}, err
	}
	for _, c := range cands {
		if c.ID == id {
			return c, nil
		}
	}
	return ISOCandidate{}, sql.ErrNoRows
}

// ISODownloadPlan is a preview; planning writes nothing.
type ISODownloadPlan struct {
	Items      []ISODownloadPlanItem
	TotalBytes int64
	Warnings   []string
}

type ISODownloadPlanItem struct {
	CandidateID int64
	Name        string
	TitleID     string
	MediaID     string
	Disc        int
	Size        int64
	MatchStatus string
	OutputName  string
	Conflict    string
}

// PlanISODownload previews downloading the selected candidates.
func (e *ConversionEngine) PlanISODownload(ctx context.Context, candidateIDs []int64) (ISODownloadPlan, error) {
	settings, err := e.idx.ConversionSettings(ctx)
	if err != nil {
		return ISODownloadPlan{}, err
	}
	if !settings.ISOArchiveEnabled || len(settings.ISOArchiveItems) == 0 {
		return ISODownloadPlan{}, ErrConversionRouteUnavailable
	}
	if len(candidateIDs) == 0 || len(candidateIDs) > 100 {
		return ISODownloadPlan{}, ErrConversionInvalid
	}
	plan := ISODownloadPlan{Items: []ISODownloadPlanItem{}, Warnings: []string{isoOwnershipWarning}}
	seen := map[int64]bool{}
	seenNames := map[string]bool{}
	for _, id := range candidateIDs {
		if id < 1 || seen[id] {
			return ISODownloadPlan{}, ErrConversionInvalid
		}
		seen[id] = true
		cand, err := e.isoCandidateByID(ctx, id)
		if err != nil {
			return ISODownloadPlan{}, err
		}
		item := ISODownloadPlanItem{
			CandidateID: id, Name: cand.Name, TitleID: cand.TitleID,
			MediaID: cand.MediaID, Disc: cand.Disc, Size: cand.Size,
			MatchStatus: cand.MatchStatus,
			OutputName:  "originals/" + sanitizeImportName(cand.Name),
		}
		switch {
		case cand.MatchStatus == "already_have_original" || cand.MatchStatus == "downloaded":
			item.Conflict = "an original ISO for this title/disc is already in the output area"
		case seenNames[item.OutputName]:
			item.Conflict = "duplicate output in this plan: " + item.OutputName
		case e.outputExists(item.OutputName):
			item.Conflict = "output already exists: " + item.OutputName
		}
		seenNames[item.OutputName] = true
		plan.TotalBytes += cand.Size
		plan.Items = append(plan.Items, item)
	}
	if ok, _, _ := e.dirStatus(e.opts.OutputDir); !ok {
		plan.Warnings = append(plan.Warnings, "The conversion output area is unavailable.")
	}
	return plan, nil
}

// StartISODownload confirms a previewed plan and starts a persistent
// iso-download job. confirm must be true.
func (e *ConversionEngine) StartISODownload(ctx context.Context, candidateIDs []int64, confirm bool) (ConversionJob, error) {
	if !confirm {
		return ConversionJob{}, ErrConversionInvalid
	}
	plan, err := e.PlanISODownload(ctx, candidateIDs)
	if err != nil {
		return ConversionJob{}, err
	}
	for _, item := range plan.Items {
		if item.Conflict != "" {
			return ConversionJob{}, ErrConversionOutputConflict
		}
	}
	settings, err := e.idx.ConversionSettings(ctx)
	if err != nil {
		return ConversionJob{}, err
	}
	if err := e.validateRunnable(ctx, "iso-download", "internet-archive", settings); err != nil {
		return ConversionJob{}, err
	}
	if err := e.checkConversionSpace(plan.TotalBytes, plan.TotalBytes); err != nil {
		return ConversionJob{}, err
	}
	candidates := make([]ISOCandidate, len(plan.Items))
	for n, item := range plan.Items {
		cand, err := e.isoCandidateByID(ctx, item.CandidateID)
		if err != nil {
			return ConversionJob{}, err
		}
		candidates[n] = cand
	}
	now := tuNowMS()
	tx, err := e.idx.db.BeginTx(ctx, nil)
	if err != nil {
		return ConversionJob{}, err
	}
	defer tx.Rollback()
	var jobID int64
	err = tx.QueryRowContext(ctx, `INSERT INTO conversion_jobs
	 (kind,route,status,verify,total,created_ms,started_ms)
	 VALUES('iso-download','iso-download','running',1,?,?,?) RETURNING id`,
		len(plan.Items), now, now).Scan(&jobID)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint") {
			return ConversionJob{}, ErrConversionBusy
		}
		return ConversionJob{}, err
	}
	for _, cand := range candidates {
		if _, err := tx.ExecContext(ctx, `INSERT INTO conversion_job_items
		 (job_id,provider,stage,route,name,title_id,media_id,disc,discs,edition,source_name,source_kind,bytes_total,notes,updated_ms)
		 VALUES(?,'internet-archive','preparing','iso-download',?,?,?,?,?,?,?,?,?,?,?)`,
			jobID, cand.Name, cand.TitleID, cand.MediaID, cand.Disc, cand.Discs,
			cand.Edition, cand.Name, "iso", cand.Size,
			fmt.Sprintf("iso_candidate:%d", cand.ID), now); err != nil {
			return ConversionJob{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint") {
			return ConversionJob{}, ErrConversionBusy
		}
		return ConversionJob{}, err
	}
	job, err := e.idx.conversionJob(ctx, jobID)
	if err != nil {
		return ConversionJob{}, err
	}
	e.launch(job)
	return job, nil
}

func parseISOCandidateNote(notes string) int64 {
	for _, field := range strings.Fields(notes) {
		if strings.HasPrefix(field, "iso_candidate:") {
			id, _ := strconv.ParseInt(strings.TrimPrefix(field, "iso_candidate:"), 10, 64)
			return id
		}
	}
	return 0
}

// processISODownloadItem downloads, verifies (size/hash vs archive
// metadata when available, plus disc identity probe) and publishes
// one original ISO to /output/originals, never overwriting.
func (e *ConversionEngine) processISODownloadItem(ctx context.Context, job ConversionJob, item ConversionJobItem, settings ConversionSettings) {
	e.setStage(item.ID, "preparing")
	candidateID := parseISOCandidateNote(item.Notes)
	cand, err := e.isoCandidateByID(ctx, candidateID)
	if err != nil {
		e.failItem(item, "source_unavailable")
		return
	}
	if err := e.checkConversionSpace(cand.Size, cand.Size); err != nil {
		e.failItem(item, spaceErrorKind(err, "workspace_unavailable"))
		return
	}
	if e.opts.ISOArchiveResolve == nil {
		e.failItem(item, "iso_archive_disabled")
		return
	}
	client, err := e.opts.ISOArchiveResolve(ctx)
	if err != nil || client == nil {
		e.failItem(item, "iso_archive_disabled")
		return
	}
	workRoot, err := ensureSafeSubdir(e.opts.WorkspaceDir, "conversion",
		fmt.Sprintf("job-%d-item-%d", job.ID, item.ID))
	if err != nil {
		e.failItem(item, "workspace_unavailable")
		return
	}
	defer os.RemoveAll(workRoot)
	if entries, err := os.ReadDir(workRoot); err == nil {
		for _, entry := range entries {
			_ = os.RemoveAll(filepath.Join(workRoot, entry.Name()))
		}
	}
	e.setStage(item.ID, "converting") // downloading
	reporter := &progressReporter{engine: e, itemID: item.ID}
	tmpPath := filepath.Join(workRoot, "download.iso.part")
	out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		e.failItem(item, "workspace_unavailable")
		return
	}
	maxBytes := cand.Size
	if maxBytes <= 0 {
		maxBytes = 32 << 30
	} else {
		maxBytes += 1 << 20
	}
	size, sha, fetchErr := client.Fetch(ctx, cand.ProviderRef, maxBytes, out, reporter.report)
	closeErr := out.Close()
	if fetchErr != nil || closeErr != nil {
		if ctx.Err() != nil {
			e.abortedItem(job, item)
			return
		}
		e.failItem(item, "provider_unavailable")
		return
	}
	e.setStage(item.ID, "verifying")
	if cand.Size > 0 && size != cand.Size {
		e.failItem(item, "iso_integrity_failed")
		return
	}
	if cand.SHA256 != "" && !strings.EqualFold(sha, cand.SHA256) {
		e.failItem(item, "iso_integrity_failed")
		return
	}
	probe, err := probeISOFile(tmpPath)
	if err != nil {
		e.failItem(item, "iso_integrity_failed")
		return
	}
	if cand.TitleID != "" && probe.TitleID != cand.TitleID ||
		cand.MediaID != "" && probe.MediaID != cand.MediaID {
		e.failItem(item, "iso_integrity_failed")
		return
	}
	e.setStage(item.ID, "publishing")
	originals, err := ensureSafeSubdir(e.opts.OutputDir, "originals")
	if err != nil {
		e.failItem(item, "output_unavailable")
		return
	}
	finalName := sanitizeImportName(cand.Name)
	dest := filepath.Join(originals, finalName)
	if _, err := os.Lstat(dest); err == nil {
		e.failItem(item, "output_conflict")
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		e.failItem(item, string(ConvErrIO))
		return
	}
	// Publish intent for crash reconciliation.
	outputName := "originals/" + finalName
	_, _ = e.idx.db.ExecContext(context.Background(), `UPDATE conversion_job_items
	 SET title_id=?,media_id=?,disc=?,discs=?,output_name=?,output_size=?,
	 output_format=?,sha256=?,updated_ms=? WHERE id=?`,
		probe.TitleID, probe.MediaID, probe.Disc, probe.Discs, outputName,
		size, string(FormatISOOriginal), sha, tuNowMS(), item.ID)
	if err := moveTree(tmpPath, dest); err != nil {
		_, _ = e.idx.db.ExecContext(context.Background(), `UPDATE conversion_job_items
		 SET output_name='',output_size=0,output_format='',sha256='',updated_ms=? WHERE id=?`,
			tuNowMS(), item.ID)
		if errors.Is(err, ErrConversionOutputConflict) {
			e.failItem(item, "output_conflict")
			return
		}
		e.failItem(item, string(ConvErrIO))
		return
	}
	syncDir(originals)
	if _, err := e.recordOutput(ctx, ConversionOutput{
		Name: outputName, Format: string(FormatISOOriginal), Route: "iso-download",
		TitleID: probe.TitleID, MediaID: probe.MediaID,
		Disc: probe.Disc, Discs: probe.Discs, Size: size, SHA256: sha,
		SourceName: cand.Name, Verified: true,
		GameName: e.gameNameFor(ctx, probe.TitleID, cand.Name),
		Edition:  cand.Edition, Region: cand.Region,
	}); err != nil {
		e.failItem(item, string(ConvErrIO))
		return
	}
	_, _ = e.idx.db.ExecContext(context.Background(),
		"UPDATE iso_candidates SET match_status='downloaded' WHERE id=?", cand.ID)
	notes := sanitizeConversionText(fmt.Sprintf(
		"iso_candidate:%d Original ISO downloaded from allowlisted archive item; %s",
		cand.ID, isoOwnershipWarning), 512)
	_, _ = e.idx.db.ExecContext(context.Background(), `UPDATE conversion_job_items
	 SET status='completed',stage='completed',title_id=?,media_id=?,disc=?,discs=?,
	 bytes_done=bytes_total,speed_bps=0,output_name=?,output_size=?,output_format=?,
	 sha256=?,error_kind='',error_message='',notes=?,updated_ms=? WHERE id=?`,
		probe.TitleID, probe.MediaID, probe.Disc, probe.Discs, outputName,
		size, string(FormatISOOriginal), sha, notes, tuNowMS(), item.ID)
}
