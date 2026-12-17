package library

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// TitleUpdateEngine runs at most one persistent title-update job at a
// time, sequentially (XboxUnity answers after an ~11s delay and has no
// Range support, so pausing cancels the in-flight download, removes its
// .part file and restarts that item from scratch on resume). Like the
// batch engine it requires exclusive ownership of the data directory;
// construction reconciles jobs a previous process left running.
type TitleUpdateEngine struct {
	idx     *Index
	resolve func(ctx context.Context) ([]TitleUpdateProvider, error)
	opts    TitleUpdateEngineOptions

	mu       sync.Mutex
	activeID int64
	cancel   context.CancelFunc
	done     chan struct{}
	closing  bool
	wg       sync.WaitGroup
}

// TitleUpdateEngineOptions configures staging. DownloadsDir is the
// operator downloads area (default /downloads in the NAS); when absent
// or unwritable, downloads/imports are disabled while checks and
// metadata keep working.
type TitleUpdateEngineOptions struct {
	DownloadsDir     string
	MaxDownloadBytes int64 // default 2GiB
	// FreeBytes is a test seam overriding statfs.
	FreeBytes func(dir string) (int64, bool)
}

const (
	defaultMaxTUBytes = 2 << 30
	tuSpaceMargin     = 64 << 20
)

func NewTitleUpdateEngine(idx *Index, resolve func(ctx context.Context) ([]TitleUpdateProvider, error), opts TitleUpdateEngineOptions) (*TitleUpdateEngine, error) {
	if opts.MaxDownloadBytes <= 0 {
		opts.MaxDownloadBytes = defaultMaxTUBytes
	}
	e := &TitleUpdateEngine{idx: idx, resolve: resolve, opts: opts}
	ctx := context.Background()
	for _, stmt := range []string{
		"UPDATE title_update_jobs SET status='interrupted',error='interrupted' WHERE status='running'",
		"UPDATE title_update_job_items SET status='pending',speed_bps=0 WHERE status='running'",
		"UPDATE title_updates SET status='available' WHERE status='downloading'",
	} {
		if _, err := idx.db.ExecContext(ctx, stmt); err != nil {
			return nil, err
		}
	}
	e.removeStaleParts()
	return e, nil
}

// Close stops the active job and leaves it interrupted (resumable after
// restart), exactly like a crash would. A paused job stays paused.
func (e *TitleUpdateEngine) Close() {
	e.mu.Lock()
	e.closing = true
	if e.cancel != nil {
		e.cancel()
	}
	e.mu.Unlock()
	e.wg.Wait()
	ctx := context.Background()
	_, _ = e.idx.db.ExecContext(ctx,
		"UPDATE title_update_jobs SET status='interrupted',error='interrupted' WHERE status='running'")
	_, _ = e.idx.db.ExecContext(ctx,
		"UPDATE title_update_job_items SET status='pending',speed_bps=0 WHERE status='running'")
	_, _ = e.idx.db.ExecContext(ctx,
		"UPDATE title_updates SET status='available' WHERE status='downloading'")
	e.removeStaleParts()
}

func (e *TitleUpdateEngine) providers(ctx context.Context) ([]TitleUpdateProvider, error) {
	providers, err := e.resolve(ctx)
	if err != nil {
		return nil, err
	}
	if len(providers) == 0 {
		return nil, ErrTUProviderDisabled
	}
	return providers, nil
}

// DownloadsStatus reports whether staging is usable and its free bytes
// (0 when unknown). The downloads root itself is never created: an
// absent mount disables downloads/imports only.
func (e *TitleUpdateEngine) DownloadsStatus() (bool, int64) {
	available, free, _ := e.downloadsStatus()
	return available, free
}

// downloadsStatus also reports whether free bytes are known, so a
// genuinely full staging area (0 free) is not mistaken for unknown.
func (e *TitleUpdateEngine) downloadsStatus() (bool, int64, bool) {
	dir := e.opts.DownloadsDir
	if dir == "" {
		return false, 0, false
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false, 0, false
	}
	if e.opts.FreeBytes != nil {
		free, known := e.opts.FreeBytes(dir)
		return true, max(free, 0), known
	}
	free, writable, known := downloadsFree(dir)
	if !writable {
		return false, 0, known
	}
	return true, max(free, 0), known
}

func (e *TitleUpdateEngine) checkSpace(needed int64) error {
	available, free, known := e.downloadsStatus()
	if !available {
		return ErrTUDownloadsUnavailable
	}
	if needed > 0 && known && free < needed+tuSpaceMargin {
		return ErrTUInsufficientSpace
	}
	return nil
}

// ---- Job creation ----------------------------------------------------------

func (e *TitleUpdateEngine) createJob(ctx context.Context, kind string, items []TitleUpdateJobItem) (TitleUpdateJob, error) {
	now := tuNowMS()
	tx, err := e.idx.db.BeginTx(ctx, nil)
	if err != nil {
		return TitleUpdateJob{}, err
	}
	defer tx.Rollback()
	var id int64
	err = tx.QueryRowContext(ctx, `INSERT INTO title_update_jobs
	 (kind,status,total,created_ms,started_ms) VALUES(?,'running',?,?,?) RETURNING id`,
		kind, len(items), now, now).Scan(&id)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint") {
			return TitleUpdateJob{}, ErrTUBusy
		}
		return TitleUpdateJob{}, err
	}
	for _, item := range items {
		if _, err := tx.ExecContext(ctx, `INSERT INTO title_update_job_items
		 (job_id,item_key,title_id,update_id,bytes_total,updated_ms) VALUES(?,?,?,?,?,?)`,
			id, item.ItemKey, item.TitleID, item.UpdateID, item.BytesTotal, now); err != nil {
			return TitleUpdateJob{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint") {
			return TitleUpdateJob{}, ErrTUBusy
		}
		return TitleUpdateJob{}, err
	}
	return e.idx.tuJob(ctx, id)
}

// StartCheck starts a sequential check job for explicit titles or every
// visible title with a Title ID. Providers must be enabled (opt-in).
func (e *TitleUpdateEngine) StartCheck(ctx context.Context, titleIDs []string, all bool) (TitleUpdateJob, error) {
	if all == (len(titleIDs) > 0) || len(titleIDs) > 500 {
		return TitleUpdateJob{}, ErrTUInvalid
	}
	providers, err := e.providers(ctx)
	if err != nil {
		return TitleUpdateJob{}, err
	}
	titles, order, err := e.idx.tuCatalog(ctx)
	if err != nil {
		return TitleUpdateJob{}, err
	}
	var ids []string
	if all {
		ids = append(ids, order...)
		slices.Sort(ids)
	} else {
		seen := map[string]bool{}
		for _, raw := range titleIDs {
			id := strings.ToUpper(strings.TrimSpace(raw))
			if !validTitleID(id) {
				return TitleUpdateJob{}, ErrTUInvalid
			}
			if seen[id] {
				continue
			}
			seen[id] = true
			if _, ok := titles[id]; !ok {
				return TitleUpdateJob{}, ErrTUTitle
			}
			ids = append(ids, id)
		}
	}
	items := make([]TitleUpdateJobItem, len(ids))
	for i, id := range ids {
		items[i] = TitleUpdateJobItem{ItemKey: id, TitleID: id}
	}
	job, err := e.createJob(ctx, "check", items)
	if err != nil {
		return TitleUpdateJob{}, err
	}
	if len(items) == 0 {
		e.finishJob(ctx, job.ID)
		return e.idx.tuJob(ctx, job.ID)
	}
	e.launch(job, providers)
	return job, nil
}

// StartDownload starts a download job for explicit update IDs only.
// Compatible updates may download; unknown compatibility requires the
// explicit allowUnknown override; incompatible updates never download.
// More than one update requires confirm.
func (e *TitleUpdateEngine) StartDownload(ctx context.Context, updateIDs []int64, confirm, allowUnknown bool) (TitleUpdateJob, error) {
	if len(updateIDs) == 0 || len(updateIDs) > 200 {
		return TitleUpdateJob{}, ErrTUInvalid
	}
	seen := map[int64]bool{}
	ids := []int64{}
	for _, id := range updateIDs {
		if id < 1 {
			return TitleUpdateJob{}, ErrTUInvalid
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) > 1 && !confirm {
		return TitleUpdateJob{}, ErrTUConfirmation
	}
	if available, _ := e.DownloadsStatus(); !available {
		return TitleUpdateJob{}, ErrTUDownloadsUnavailable
	}
	providers, err := e.providers(ctx)
	if err != nil {
		return TitleUpdateJob{}, err
	}
	byName := map[string]bool{}
	for _, p := range providers {
		byName[p.Name()] = true
	}
	titles, _, err := e.idx.tuCatalog(ctx)
	if err != nil {
		return TitleUpdateJob{}, err
	}
	items := []TitleUpdateJobItem{}
	var needed int64
	for _, id := range ids {
		u, err := e.idx.titleUpdateByID(ctx, id)
		if err != nil {
			return TitleUpdateJob{}, err // sql.ErrNoRows when absent
		}
		switch u.Status {
		case "downloaded", "duplicate":
			return TitleUpdateJob{}, ErrTUInvalid
		case "downloading":
			return TitleUpdateJob{}, ErrTUBusy
		}
		if !byName[u.Provider] {
			return TitleUpdateJob{}, ErrTUProviderDisabled
		}
		var bases []Item
		if d := titles[u.TitleID]; d != nil {
			bases = d.bases
		}
		switch status, _ := candidateCompatibility(bases, u); status {
		case "compatible":
		case "unknown":
			if !allowUnknown {
				return TitleUpdateJob{}, ErrTUIncompatible
			}
		default:
			return TitleUpdateJob{}, ErrTUIncompatible
		}
		if u.Size > e.opts.MaxDownloadBytes {
			return TitleUpdateJob{}, ErrTUInvalid
		}
		needed += u.Size
		items = append(items, TitleUpdateJobItem{
			ItemKey: strconv.FormatInt(id, 10), TitleID: u.TitleID,
			UpdateID: id, BytesTotal: u.Size,
		})
	}
	if err := e.checkSpace(needed); err != nil {
		return TitleUpdateJob{}, err
	}
	job, err := e.createJob(ctx, "download", items)
	if err != nil {
		return TitleUpdateJob{}, err
	}
	e.launch(job, providers)
	return job, nil
}

// ---- Job control -----------------------------------------------------------

func (e *TitleUpdateEngine) transition(ctx context.Context, id int64, to string, from ...string) error {
	placeholders := strings.Repeat("?,", len(from))
	args := []any{to, id}
	for _, s := range from {
		args = append(args, s)
	}
	res, err := e.idx.db.ExecContext(ctx,
		"UPDATE title_update_jobs SET status=? WHERE id=? AND status IN ("+
			strings.TrimSuffix(placeholders, ",")+")", args...)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint") {
			return ErrTUBusy
		}
		return err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return nil
	}
	if _, err := e.idx.tuJob(ctx, id); err != nil {
		return err
	}
	return ErrTUTransition
}

func (e *TitleUpdateEngine) launch(job TitleUpdateJob, providers []TitleUpdateProvider) {
	e.mu.Lock()
	if e.closing {
		e.mu.Unlock()
		return
	}
	if e.activeID == job.ID {
		// A previous run of this job is still winding down (pause or
		// cancel raced a resume); relaunch once it exits if the job
		// is running again.
		done := e.done
		e.mu.Unlock()
		go func() {
			<-done
			current, err := e.idx.tuJob(context.Background(), job.ID)
			if err == nil && current.Status == "running" {
				e.launch(current, providers)
			}
		}()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	e.activeID, e.cancel, e.done = job.ID, cancel, done
	e.wg.Add(1)
	e.mu.Unlock()
	go e.run(ctx, job, providers, done)
}

// stopActive cancels the in-flight item of job id and waits for the run
// goroutine to finish cleanup, bounded so a provider ignoring context
// cannot hang the request forever.
func (e *TitleUpdateEngine) stopActive(ctx context.Context, id int64) {
	e.mu.Lock()
	var done chan struct{}
	if e.activeID == id && e.cancel != nil {
		e.cancel()
		done = e.done
	}
	e.mu.Unlock()
	if done == nil {
		return
	}
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	case <-ctx.Done():
	}
}

// Pause stops between items and cancels any in-flight download; the
// item returns to pending and its .part file is removed (XboxUnity has
// no Range support, so resume restarts that item from scratch).
func (e *TitleUpdateEngine) Pause(ctx context.Context, id int64) (TitleUpdateJob, error) {
	if err := e.transition(ctx, id, "paused", "running"); err != nil {
		return TitleUpdateJob{}, err
	}
	e.stopActive(ctx, id)
	return e.idx.tuJob(ctx, id)
}

// Resume continues a paused or interrupted job with freshly resolved
// providers and current settings.
func (e *TitleUpdateEngine) Resume(ctx context.Context, id int64) (TitleUpdateJob, error) {
	job, err := e.idx.tuJob(ctx, id)
	if err != nil {
		return TitleUpdateJob{}, err
	}
	if job.Status != "paused" && job.Status != "interrupted" {
		return TitleUpdateJob{}, ErrTUTransition
	}
	providers, err := e.validateRunnable(ctx, job)
	if err != nil {
		return TitleUpdateJob{}, err
	}
	if err := e.transition(ctx, id, "running", "paused", "interrupted"); err != nil {
		return TitleUpdateJob{}, err
	}
	_, _ = e.idx.db.ExecContext(ctx,
		"UPDATE title_update_jobs SET error='',finished_ms=0,started_ms=? WHERE id=?", tuNowMS(), id)
	job, err = e.idx.tuJob(ctx, id)
	if err != nil {
		return TitleUpdateJob{}, err
	}
	e.launch(job, providers)
	return job, nil
}

// Cancel stops a job; in-flight and unprocessed items are skipped and
// partial downloads are removed.
func (e *TitleUpdateEngine) Cancel(ctx context.Context, id int64) (TitleUpdateJob, error) {
	if err := e.transition(ctx, id, "cancelled", "running", "paused", "interrupted"); err != nil {
		return TitleUpdateJob{}, err
	}
	e.stopActive(ctx, id)
	e.finalizeCancelled(ctx, id)
	return e.idx.tuJob(ctx, id)
}

// RetryFailed resets failed items to pending and runs the job again.
// The original download approval stands, but incompatible updates and
// disabled providers are still refused at item time.
func (e *TitleUpdateEngine) RetryFailed(ctx context.Context, id int64) (TitleUpdateJob, error) {
	job, err := e.idx.tuJob(ctx, id)
	if err != nil {
		return TitleUpdateJob{}, err
	}
	switch job.Status {
	case "completed", "failed", "cancelled", "interrupted", "paused":
	default:
		return TitleUpdateJob{}, ErrTUTransition
	}
	if job.Failed == 0 {
		return TitleUpdateJob{}, ErrTUTransition
	}
	providers, err := e.validateRunnable(ctx, job)
	if err != nil {
		return TitleUpdateJob{}, err
	}
	tx, err := e.idx.db.BeginTx(ctx, nil)
	if err != nil {
		return TitleUpdateJob{}, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE title_updates SET status='available',error_kind=''
	 WHERE status='failed' AND id IN (SELECT update_id FROM title_update_job_items
	  WHERE job_id=? AND status='failed')`, id); err != nil {
		return TitleUpdateJob{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE title_update_job_items
	 SET status='pending',bytes_done=0,speed_bps=0,error_kind='',updated_ms=?
	 WHERE job_id=? AND status='failed'`, tuNowMS(), id); err != nil {
		return TitleUpdateJob{}, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE title_update_jobs SET status='running',error='',
	 finished_ms=0,started_ms=? WHERE id=? AND status IN ('completed','failed','cancelled','interrupted','paused')`,
		tuNowMS(), id)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint") {
			return TitleUpdateJob{}, ErrTUBusy
		}
		return TitleUpdateJob{}, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return TitleUpdateJob{}, ErrTUTransition
	}
	if err := tx.Commit(); err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint") {
			return TitleUpdateJob{}, ErrTUBusy
		}
		return TitleUpdateJob{}, err
	}
	job, err = e.idx.tuJob(ctx, id)
	if err != nil {
		return TitleUpdateJob{}, err
	}
	e.launch(job, providers)
	return job, nil
}

// validateRunnable re-resolves providers and staging for resume/retry.
func (e *TitleUpdateEngine) validateRunnable(ctx context.Context, job TitleUpdateJob) ([]TitleUpdateProvider, error) {
	providers, err := e.providers(ctx)
	if err != nil {
		return nil, err
	}
	if job.Kind == "download" {
		if available, _ := e.DownloadsStatus(); !available {
			return nil, ErrTUDownloadsUnavailable
		}
		byName := map[string]bool{}
		for _, p := range providers {
			byName[p.Name()] = true
		}
		rows, err := e.idx.db.QueryContext(ctx, `SELECT DISTINCT u.provider FROM title_updates u
		 JOIN title_update_job_items i ON i.update_id=u.id
		 WHERE i.job_id=? AND i.status IN ('pending','failed')`, job.ID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return nil, err
			}
			if !byName[name] {
				return nil, ErrTUProviderDisabled
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return providers, nil
}

func (e *TitleUpdateEngine) finalizeCancelled(ctx context.Context, id int64) {
	_, _ = e.idx.db.ExecContext(ctx, `UPDATE title_updates SET status='available'
	 WHERE status='downloading' AND id IN (SELECT update_id FROM title_update_job_items
	  WHERE job_id=? AND status IN ('pending','running'))`, id)
	_, _ = e.idx.db.ExecContext(ctx,
		"UPDATE title_update_job_items SET status='skipped',speed_bps=0,updated_ms=? WHERE job_id=? AND status IN ('pending','running')",
		tuNowMS(), id)
	_, _ = e.idx.db.ExecContext(ctx,
		"UPDATE title_update_jobs SET finished_ms=? WHERE id=? AND status='cancelled' AND finished_ms=0",
		tuNowMS(), id)
}

func (e *TitleUpdateEngine) finishJob(ctx context.Context, id int64) {
	job, err := e.idx.tuJob(ctx, id)
	if err != nil || job.Status != "running" {
		return
	}
	if job.Pending+job.Running > 0 {
		return
	}
	status, jobError := "completed", ""
	if job.Failed > 0 && job.Success+job.Skipped == 0 {
		status, jobError = "failed", "items_failed"
	}
	_, _ = e.idx.db.ExecContext(ctx,
		"UPDATE title_update_jobs SET status=?,error=?,finished_ms=? WHERE id=? AND status='running'",
		status, jobError, tuNowMS(), id)
}

// ---- Run loop (sequential) -------------------------------------------------

func (e *TitleUpdateEngine) run(ctx context.Context, job TitleUpdateJob, providers []TitleUpdateProvider, done chan struct{}) {
	defer e.wg.Done()
	defer close(done)
	defer func() {
		e.mu.Lock()
		if e.activeID == job.ID && e.done == done {
			e.activeID, e.cancel, e.done = 0, nil, nil
		}
		e.mu.Unlock()
	}()
	for {
		if ctx.Err() != nil {
			break
		}
		var status string
		if err := e.idx.db.QueryRowContext(ctx,
			"SELECT status FROM title_update_jobs WHERE id=?", job.ID).Scan(&status); err != nil {
			return
		}
		if status != "running" {
			break
		}
		item, ok, err := e.claim(ctx, job.ID)
		if err != nil {
			return
		}
		if !ok {
			break
		}
		if job.Kind == "check" {
			e.processCheck(ctx, job, item, providers)
		} else {
			e.processDownload(ctx, job, item, providers)
		}
	}
	// Finalize from persisted state; pause/close leave the job resumable.
	current, err := e.idx.tuJob(context.Background(), job.ID)
	if err != nil {
		return
	}
	switch current.Status {
	case "cancelled":
		e.finalizeCancelled(context.Background(), job.ID)
	case "running":
		e.finishJob(context.Background(), job.ID)
	}
}

func (e *TitleUpdateEngine) claim(ctx context.Context, jobID int64) (TitleUpdateJobItem, bool, error) {
	var item TitleUpdateJobItem
	item.JobID = jobID
	err := e.idx.db.QueryRowContext(ctx, `UPDATE title_update_job_items
	 SET status='running',attempts=attempts+1,updated_ms=?
	 WHERE job_id=? AND item_key=(SELECT item_key FROM title_update_job_items
	  WHERE job_id=? AND status='pending' ORDER BY rowid LIMIT 1)
	 RETURNING item_key,title_id,update_id,bytes_total,attempts`,
		tuNowMS(), jobID, jobID).
		Scan(&item.ItemKey, &item.TitleID, &item.UpdateID, &item.BytesTotal, &item.Attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return item, false, nil
	}
	item.Status = "running"
	return item, err == nil, err
}

// abortedItem records an item interrupted by pause/cancel/close based
// on the job's persisted status.
func (e *TitleUpdateEngine) abortedItem(job TitleUpdateJob, item TitleUpdateJobItem) {
	ctx := context.Background()
	var status string
	_ = e.idx.db.QueryRowContext(ctx,
		"SELECT status FROM title_update_jobs WHERE id=?", job.ID).Scan(&status)
	itemStatus := "pending"
	if status == "cancelled" {
		itemStatus = "skipped"
	}
	_, _ = e.idx.db.ExecContext(ctx,
		"UPDATE title_update_job_items SET status=?,bytes_done=0,speed_bps=0,updated_ms=? WHERE job_id=? AND item_key=?",
		itemStatus, tuNowMS(), job.ID, item.ItemKey)
	if item.UpdateID != 0 {
		_, _ = e.idx.db.ExecContext(ctx,
			"UPDATE title_updates SET status='available' WHERE id=? AND status='downloading'", item.UpdateID)
	}
}

func (e *TitleUpdateEngine) completeItem(job TitleUpdateJob, item TitleUpdateJobItem, status, errorKind string) {
	_, _ = e.idx.db.ExecContext(context.Background(),
		"UPDATE title_update_job_items SET status=?,error_kind=?,speed_bps=0,updated_ms=? WHERE job_id=? AND item_key=?",
		status, errorKind, tuNowMS(), job.ID, item.ItemKey)
}

func tuErrorKind(err error) string {
	kind := batchErrorKind(err)
	return kind
}

func (e *TitleUpdateEngine) processCheck(ctx context.Context, job TitleUpdateJob, item TitleUpdateJobItem, providers []TitleUpdateProvider) {
	now := tuNowMS()
	succeeded := 0
	remote := 0
	firstKind := ""
	names := []string{}
	for _, provider := range providers {
		names = append(names, provider.Name())
		cands, err := provider.ListTitleUpdates(ctx, item.TitleID)
		if err != nil {
			if ctx.Err() != nil {
				e.abortedItem(job, item)
				return
			}
			if firstKind == "" {
				firstKind = tuErrorKind(err)
			}
			continue
		}
		succeeded++
		for _, cand := range cands {
			cand.Provider = provider.Name()
			if cand.TitleID == "" {
				cand.TitleID = item.TitleID
			}
			if !strings.EqualFold(cand.TitleID, item.TitleID) {
				continue // never attach another title's updates
			}
			if e.idx.upsertCandidate(ctx, cand, now) {
				remote++
			}
		}
	}
	if ctx.Err() != nil {
		e.abortedItem(job, item)
		return
	}
	status := "failed"
	switch {
	case succeeded == len(providers):
		status = "ok"
	case succeeded > 0:
		status = "partial"
	}
	_ = e.idx.recordCheck(ctx, titleUpdateCheck{
		TitleID: item.TitleID, Provider: strings.Join(names, ","),
		CheckedMS: tuNowMS(), Status: status, ErrorKind: firstKind, RemoteCount: remote,
	})
	if succeeded > 0 {
		e.completeItem(job, item, "success", "")
	} else {
		e.completeItem(job, item, "failed", firstNonEmptyKind(firstKind, "provider_unavailable"))
	}
}

// ---- Download --------------------------------------------------------------

var errTUTooLarge = errors.New("library: title update exceeds size limit")

type tuCountingWriter struct {
	w        io.Writer
	hash     io.Writer
	count    int64
	max      int64
	onReport func(done int64, speed int64)
	lastAt   time.Time
	lastDone int64
}

func (c *tuCountingWriter) Write(p []byte) (int, error) {
	if c.count+int64(len(p)) > c.max {
		return 0, errTUTooLarge
	}
	n, err := c.w.Write(p)
	if n > 0 {
		_, _ = c.hash.Write(p[:n])
		c.count += int64(n)
		if c.onReport != nil && time.Since(c.lastAt) >= 500*time.Millisecond {
			elapsed := time.Since(c.lastAt).Seconds()
			speed := int64(0)
			if elapsed > 0 {
				speed = int64(float64(c.count-c.lastDone) / elapsed)
			}
			c.lastAt, c.lastDone = time.Now(), c.count
			c.onReport(c.count, speed)
		}
	}
	return n, err
}

func (e *TitleUpdateEngine) failDownload(job TitleUpdateJob, item TitleUpdateJobItem, kind string) {
	_, _ = e.idx.db.ExecContext(context.Background(),
		"UPDATE title_updates SET status='failed',error_kind=? WHERE id=?", kind, item.UpdateID)
	e.completeItem(job, item, "failed", kind)
}

func (e *TitleUpdateEngine) processDownload(ctx context.Context, job TitleUpdateJob, item TitleUpdateJobItem, providers []TitleUpdateProvider) {
	u, err := e.idx.titleUpdateByID(ctx, item.UpdateID)
	if err != nil {
		e.completeItem(job, item, "failed", "not_found")
		return
	}
	if u.Status == "downloaded" || u.Status == "duplicate" {
		e.completeItem(job, item, "success", "")
		return
	}
	// Duplicate content already staged: do not download again.
	if other, ok := e.duplicateOf(ctx, u); ok {
		_, _ = e.idx.db.ExecContext(ctx, `UPDATE title_updates SET status='duplicate',
		 sha256=?,verification=?,downloaded_ms=?,error_kind='' WHERE id=?`,
			other.SHA256, other.Verification, tuNowMS(), u.ID)
		e.completeItem(job, item, "success", "")
		return
	}
	// Re-check compatibility against the current catalog; incompatible
	// never downloads even if the catalog changed since approval.
	titles, _, err := e.idx.tuCatalog(ctx)
	if err == nil {
		var bases []Item
		if d := titles[u.TitleID]; d != nil {
			bases = d.bases
		}
		if status, _ := candidateCompatibility(bases, u); status == "incompatible" {
			e.failDownload(job, item, "incompatible_update")
			return
		}
	}
	var provider TitleUpdateProvider
	for _, p := range providers {
		if p.Name() == u.Provider {
			provider = p
		}
	}
	if provider == nil {
		e.failDownload(job, item, "provider_disabled")
		return
	}
	if err := e.checkSpace(u.Size); err != nil {
		kind := "downloads_unavailable"
		if errors.Is(err, ErrTUInsufficientSpace) {
			kind = "insufficient_space"
		}
		e.failDownload(job, item, kind)
		return
	}
	dir, err := e.stagingDir(u.TitleID)
	if err != nil {
		e.failDownload(job, item, "downloads_unavailable")
		return
	}
	partPath := filepath.Join(dir, fmt.Sprintf(".update-%d.part", u.ID))
	part, err := createPartFile(partPath)
	if err != nil {
		e.failDownload(job, item, "unsafe_path")
		return
	}
	_, _ = e.idx.db.ExecContext(ctx,
		"UPDATE title_updates SET status='downloading',error_kind='' WHERE id=?", u.ID)
	maxBytes := e.opts.MaxDownloadBytes
	if u.Size > 0 && u.Size < maxBytes {
		maxBytes = u.Size // declared size is exact for both providers
	}
	hash := sha256.New()
	writer := &tuCountingWriter{
		w: part, hash: hash, max: maxBytes, lastAt: time.Now(),
		onReport: func(done, speed int64) {
			_, _ = e.idx.db.ExecContext(context.Background(),
				"UPDATE title_update_job_items SET bytes_done=?,speed_bps=?,updated_ms=? WHERE job_id=? AND item_key=?",
				done, speed, tuNowMS(), job.ID, item.ItemKey)
		},
	}
	cand := TitleUpdateCandidate{
		Provider: u.Provider, Ref: u.ProviderRef, TitleID: u.TitleID, MediaID: u.MediaID,
		BaseVersion: u.BaseVersion, TUNumber: u.TUNumber, RawVersion: u.RawVersion,
		Name: u.Name, Size: u.Size, ContentID: u.ContentID, Filename: u.Filename,
		SourceHost: u.SourceHost,
	}
	result, fetchErr := provider.FetchTitleUpdate(ctx, cand, maxBytes, writer, func(done, total int64) {
		if total > 0 && item.BytesTotal == 0 {
			item.BytesTotal = total
			_, _ = e.idx.db.ExecContext(context.Background(),
				"UPDATE title_update_job_items SET bytes_total=? WHERE job_id=? AND item_key=?",
				total, job.ID, item.ItemKey)
		}
	})
	sha := fmt.Sprintf("%x", hash.Sum(nil))
	if fetchErr == nil {
		if err := part.Sync(); err != nil {
			fetchErr = err
		}
	}
	closeErr := part.Close()
	if fetchErr != nil || closeErr != nil {
		os.Remove(partPath)
		if ctx.Err() != nil {
			e.abortedItem(job, item)
			return
		}
		kind := tuErrorKind(fetchErr)
		if errors.Is(fetchErr, errTUTooLarge) {
			kind = "size_mismatch"
		}
		e.failDownload(job, item, kind)
		return
	}
	if u.Size > 0 && writer.count != u.Size {
		os.Remove(partPath)
		e.failDownload(job, item, "size_mismatch")
		return
	}
	header, kind := validateTUFile(partPath, writer.count)
	if kind != "" {
		os.Remove(partPath)
		e.failDownload(job, item, kind)
		return
	}
	if kind := headerMatchesCandidate(header, u); kind != "" {
		os.Remove(partPath)
		e.failDownload(job, item, kind)
		return
	}
	desired := sanitizeTUFileName(result.Filename)
	if desired == "" {
		desired = sanitizeTUFileName(u.Filename)
	}
	if desired == "" {
		desired = fmt.Sprintf("tu%08x_00000000", header.BaseVersion)
	}
	finalName, adopt, kind := e.selectFinalName(dir, desired, sha, u.ID)
	if kind != "" {
		os.Remove(partPath)
		e.failDownload(job, item, kind)
		return
	}
	if adopt {
		// Identical bytes already staged under the final name.
		os.Remove(partPath)
		if other, ok := e.duplicateOf(ctx, TitleUpdate{ID: u.ID, ContentID: header.ContentID, SHA256: sha}); ok {
			_ = other
			e.markDownloaded(ctx, u, header, finalName, sha, writer.count, result.SourceHost, "duplicate")
		} else {
			e.markDownloaded(ctx, u, header, finalName, sha, writer.count, result.SourceHost, "downloaded")
		}
		e.completeItem(job, item, "success", "")
		return
	}
	if err := os.Rename(partPath, filepath.Join(dir, finalName)); err != nil {
		os.Remove(partPath)
		e.failDownload(job, item, "downloads_unavailable")
		return
	}
	syncDir(dir)
	e.markDownloaded(ctx, u, header, finalName, sha, writer.count, result.SourceHost, "downloaded")
	_, _ = e.idx.db.ExecContext(context.Background(),
		"UPDATE title_update_job_items SET bytes_done=?,bytes_total=? WHERE job_id=? AND item_key=?",
		writer.count, writer.count, job.ID, item.ItemKey)
	e.completeItem(job, item, "success", "")
}

func (e *TitleUpdateEngine) markDownloaded(ctx context.Context, u TitleUpdate, header tuHeader, filename, sha string, size int64, sourceHost, status string) {
	now := tuNowMS()
	if !sourceHostPattern.MatchString(sourceHost) {
		sourceHost = u.SourceHost
	}
	name := u.Name
	if name == "" {
		name = cleanField(header.Name, 256)
	}
	_, _ = e.idx.db.ExecContext(ctx, `UPDATE title_updates SET
	 media_id=?,base_version=?,tu_number=?,raw_version=CASE WHEN raw_version=0 THEN ? ELSE raw_version END,
	 name=?,size=?,content_id=?,filename=?,sha256=?,status=?,verification='verified',
	 error_kind='',source_host=?,downloaded_ms=?,verified_ms=? WHERE id=?`,
		header.MediaID, header.BaseVersion, header.TUNumber, header.TUNumber,
		name, size, header.ContentID, filename, sha, status, sourceHost, now, now, u.ID)
}

// duplicateOf finds another staged update with the same ContentID or
// SHA-256.
func (e *TitleUpdateEngine) duplicateOf(ctx context.Context, u TitleUpdate) (TitleUpdate, bool) {
	if u.ContentID == "" && u.SHA256 == "" {
		return TitleUpdate{}, false
	}
	other, err := scanTitleUpdate(e.idx.db.QueryRowContext(ctx,
		"SELECT "+titleUpdateColumns+` FROM title_updates WHERE id<>? AND status='downloaded'
		 AND ((content_id<>'' AND content_id=?) OR (sha256<>'' AND sha256=?)) ORDER BY id LIMIT 1`,
		u.ID, u.ContentID, u.SHA256))
	return other, err == nil
}

// selectFinalName picks a collision-free staging filename. Identical
// existing bytes are adopted; different bytes get an update-ID suffix
// so two TUs sharing tu<base>_00000000 never overwrite each other.
func (e *TitleUpdateEngine) selectFinalName(dir, desired, sha string, updateID int64) (string, bool, string) {
	candidates := []string{desired, fmt.Sprintf("%s-%d", desired, updateID)}
	for n := 2; n <= 4; n++ {
		candidates = append(candidates, fmt.Sprintf("%s-%d-%d", desired, updateID, n))
	}
	for _, name := range candidates {
		path := filepath.Join(dir, name)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return name, false, ""
		}
		if err != nil || !info.Mode().IsRegular() {
			return "", false, "unsafe_path"
		}
		existingSHA, _, _, err := hashTUFile(path)
		if err != nil {
			return "", false, "unsafe_path"
		}
		if existingSHA == sha {
			return name, true, ""
		}
	}
	return "", false, "unsafe_path"
}

// ---- Staging filesystem safety ----------------------------------------------

// sanitizeTUFileName reduces a provider/operator filename to a safe
// basename, preserving ordinary TU names verbatim.
func sanitizeTUFileName(name string) string {
	name = strings.ReplaceAll(strings.TrimSpace(name), "\\", "/")
	if idx := strings.LastIndex(name, "/"); idx >= 0 {
		name = name[idx+1:]
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '.' || r == '_' || r == '-':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	name = strings.Trim(b.String(), ".")
	if name == "" || name == "." || name == ".." {
		return ""
	}
	if strings.HasPrefix(name, ".") {
		name = "_" + name
	}
	if len(name) > 128 {
		name = name[:128]
	}
	if strings.HasSuffix(strings.ToLower(name), ".part") {
		name += "_"
	}
	return name
}

// stagingDir ensures /downloads/title-updates/<TITLEID> exists with no
// symlink components below the downloads root.
func (e *TitleUpdateEngine) stagingDir(titleID string) (string, error) {
	if available, _ := e.DownloadsStatus(); !available {
		return "", ErrTUDownloadsUnavailable
	}
	dir := e.opts.DownloadsDir
	for _, part := range []string{"title-updates", titleID} {
		dir = filepath.Join(dir, part)
		if err := ensureSafeDir(dir); err != nil {
			return "", err
		}
	}
	return dir, nil
}

func ensureSafeDir(dir string) error {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.Mkdir(dir, 0755); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		info, err = os.Lstat(dir)
	}
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return ErrTUDownloadsUnavailable
	}
	return nil
}

// createPartFile creates the .part file with O_EXCL. A stale regular
// .part from an earlier attempt is removed first; a symlink or other
// non-regular entry is rejected, never followed.
func createPartFile(path string) (*os.File, error) {
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return nil, ErrTUDownloadsUnavailable
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	return os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
}

func syncDir(dir string) {
	if f, err := os.Open(dir); err == nil {
		_ = f.Sync()
		f.Close()
	}
}

// removeStaleParts deletes leftover .part files in safe staging dirs.
func (e *TitleUpdateEngine) removeStaleParts() {
	root := filepath.Join(e.opts.DownloadsDir, "title-updates")
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return
	}
	titles, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, title := range titles {
		if !title.IsDir() || title.Type()&os.ModeSymlink != 0 {
			continue
		}
		dir := filepath.Join(root, title.Name())
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".part") && entry.Type().IsRegular() {
				os.Remove(filepath.Join(dir, entry.Name()))
			}
		}
	}
}

// ---- Header validation ------------------------------------------------------

type tuHeader struct {
	TitleID     string
	MediaID     string
	BaseVersion uint32
	TUNumber    uint32
	ContentID   string
	Name        string
}

// parseTUHeader validates STFS title-update header bytes: magic,
// content type 000B0000 and a confirmed TUPD tag. 00005000 is an Xbox
// title type, not an update, and is rejected here.
func parseTUHeader(b []byte, size int64) (tuHeader, string) {
	if len(b) < 0x9726 || size < 0x9726 {
		return tuHeader{}, "invalid_package"
	}
	switch string(b[:4]) {
	case "LIVE", "PIRS", "CON ":
	default:
		return tuHeader{}, "invalid_package"
	}
	item := Item{Size: size, Kind: "unknown"}
	item.packageMetadata(b)
	if item.ContentType != "000B0000" || item.Kind != "update" || !item.UpdateConfirmed ||
		!validTitleID(item.TitleID) || !knownID(item.MediaID) ||
		item.TUNumber == 0 || item.BaseVersion == 0 || item.ContentID == "" ||
		slices.Contains(item.Issues, "malformed") {
		return tuHeader{}, "invalid_package"
	}
	return tuHeader{
		TitleID: item.TitleID, MediaID: item.MediaID, BaseVersion: item.BaseVersion,
		TUNumber: item.TUNumber, ContentID: item.ContentID, Name: item.Name,
	}, ""
}

func validateTUFile(path string, size int64) (tuHeader, string) {
	f, err := os.Open(path)
	if err != nil {
		return tuHeader{}, "invalid_package"
	}
	defer f.Close()
	b := make([]byte, 0x9726)
	if _, err := io.ReadFull(f, b); err != nil {
		return tuHeader{}, "invalid_package"
	}
	return parseTUHeader(b, size)
}

func headerMatchesCandidate(header tuHeader, u TitleUpdate) string {
	switch {
	case header.TitleID != u.TitleID:
		return "invalid_package"
	case u.MediaID != "" && header.MediaID != u.MediaID:
		return "invalid_package"
	case u.BaseVersion != 0 && header.BaseVersion != u.BaseVersion:
		return "invalid_package"
	case u.TUNumber != 0 && header.TUNumber != u.TUNumber:
		return "invalid_package"
	case u.ContentID != "" && !strings.EqualFold(header.ContentID, u.ContentID):
		return "content_id_mismatch"
	}
	return ""
}

// hashTUFile streams a regular non-symlink file, returning its SHA-256,
// size and first header bytes.
func hashTUFile(path string) (string, int64, []byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", 0, nil, ErrTUDownloadsUnavailable
	}
	f, err := os.Open(path)
	if err != nil {
		return "", 0, nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return "", 0, nil, ErrTUDownloadsUnavailable
	}
	hash := sha256.New()
	header := &limitedBuffer{limit: 0x9726}
	size, err := io.Copy(io.MultiWriter(hash, header), f)
	if err != nil {
		return "", 0, nil, err
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), size, header.buf, nil
}

type limitedBuffer struct {
	limit int
	buf   []byte
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if remaining := l.limit - len(l.buf); remaining > 0 {
		l.buf = append(l.buf, p[:min(remaining, len(p))]...)
	}
	return len(p), nil
}

// ---- Verify -----------------------------------------------------------------

// TitleUpdateVerifyResult is the verify endpoint outcome.
type TitleUpdateVerifyResult struct {
	ID           int64
	Verification string
	SHA256       string
	ErrorKind    string
}

// Verify rehashes a staged download and revalidates its header against
// the stored record.
func (e *TitleUpdateEngine) Verify(ctx context.Context, updateID int64) (TitleUpdateVerifyResult, error) {
	u, err := e.idx.titleUpdateByID(ctx, updateID)
	if err != nil {
		return TitleUpdateVerifyResult{}, err
	}
	if u.Status != "downloaded" && u.Status != "duplicate" {
		return TitleUpdateVerifyResult{}, ErrTUTransition
	}
	if available, _ := e.DownloadsStatus(); !available {
		return TitleUpdateVerifyResult{}, ErrTUDownloadsUnavailable
	}
	target := u
	if u.Status == "duplicate" {
		if other, ok := e.duplicateOf(ctx, u); ok {
			target = other
		}
	}
	result := TitleUpdateVerifyResult{ID: u.ID, Verification: "failed"}
	record := func(kind string) (TitleUpdateVerifyResult, error) {
		result.ErrorKind = kind
		_, _ = e.idx.db.ExecContext(ctx,
			"UPDATE title_updates SET verification=?,verified_ms=?,error_kind=? WHERE id=?",
			result.Verification, tuNowMS(), kind, u.ID)
		return result, nil
	}
	dir := filepath.Join(e.opts.DownloadsDir, "title-updates", target.TitleID)
	for _, part := range []string{filepath.Join(e.opts.DownloadsDir, "title-updates"), dir} {
		info, err := os.Lstat(part)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return record("file_missing")
		}
	}
	if target.Filename == "" || sanitizeTUFileName(target.Filename) != target.Filename {
		return record("file_missing")
	}
	sha, size, headerBytes, err := hashTUFile(filepath.Join(dir, target.Filename))
	if err != nil {
		return record("file_missing")
	}
	result.SHA256 = sha
	if target.SHA256 != "" && sha != target.SHA256 {
		return record("hash_mismatch")
	}
	header, kind := parseTUHeader(headerBytes, size)
	if kind != "" {
		return record(kind)
	}
	if kind := headerMatchesCandidate(header, target); kind != "" {
		return record(kind)
	}
	result.Verification = "verified"
	_, _ = e.idx.db.ExecContext(ctx,
		"UPDATE title_updates SET verification='verified',verified_ms=?,error_kind='',sha256=? WHERE id=?",
		tuNowMS(), sha, u.ID)
	return result, nil
}

// ---- Local import -----------------------------------------------------------

// TitleUpdateImportFile is one operator-placed file in /downloads/imports.
type TitleUpdateImportFile struct {
	Filename string
	Size     int64
}

func (e *TitleUpdateEngine) importsDir() (string, bool) {
	if available, _ := e.DownloadsStatus(); !available {
		return "", false
	}
	dir := filepath.Join(e.opts.DownloadsDir, "imports")
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return dir, true // absent imports folder lists empty
	}
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", false
	}
	return dir, true
}

// Imports lists regular files the operator placed in /downloads/imports.
func (e *TitleUpdateEngine) Imports(ctx context.Context) ([]TitleUpdateImportFile, bool, error) {
	dir, available := e.importsDir()
	if !available {
		return []TitleUpdateImportFile{}, false, nil
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return []TitleUpdateImportFile{}, true, nil
	}
	if err != nil {
		return []TitleUpdateImportFile{}, false, nil
	}
	out := []TitleUpdateImportFile{}
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 || !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		out = append(out, TitleUpdateImportFile{Filename: entry.Name(), Size: info.Size()})
		if len(out) >= 500 {
			break
		}
	}
	slices.SortFunc(out, func(a, b TitleUpdateImportFile) int {
		return strings.Compare(a.Filename, b.Filename)
	})
	return out, true, nil
}

// Import validates one imports-folder file by basename, copies it
// atomically into staging and removes the source. Provenance is
// provider=local-import. Nothing is installed or activated.
func (e *TitleUpdateEngine) Import(ctx context.Context, filename string) (TitleUpdate, error) {
	if filename == "" || len(filename) > 255 || filename != filepath.Base(filename) ||
		strings.ContainsAny(filename, "/\\\x00") || filename == "." || filename == ".." {
		return TitleUpdate{}, ErrTUInvalid
	}
	dir, available := e.importsDir()
	if !available {
		return TitleUpdate{}, ErrTUDownloadsUnavailable
	}
	source := filepath.Join(dir, filename)
	sha, size, headerBytes, err := hashTUFile(source)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return TitleUpdate{}, sql.ErrNoRows
		}
		return TitleUpdate{}, ErrTUInvalid
	}
	if size > e.opts.MaxDownloadBytes {
		return TitleUpdate{}, ErrTUInvalid
	}
	header, kind := parseTUHeader(headerBytes, size)
	if kind != "" {
		return TitleUpdate{}, ErrTUInvalid
	}
	// Idempotent re-import of identical bytes.
	if existing, err := scanTitleUpdate(e.idx.db.QueryRowContext(ctx,
		"SELECT "+titleUpdateColumns+" FROM title_updates WHERE provider='local-import' AND provider_ref=?", sha)); err == nil {
		os.Remove(source)
		return e.withCompatibility(ctx, existing), nil
	}
	if err := e.checkSpace(size); err != nil {
		return TitleUpdate{}, err
	}
	staging, err := e.stagingDir(header.TitleID)
	if err != nil {
		return TitleUpdate{}, ErrTUDownloadsUnavailable
	}
	desired := sanitizeTUFileName(filename)
	if desired == "" {
		desired = fmt.Sprintf("tu%08x_00000000", header.BaseVersion)
	}
	now := tuNowMS()
	status := "downloaded"
	if _, ok := e.duplicateOf(ctx, TitleUpdate{ContentID: header.ContentID, SHA256: sha}); ok {
		status = "duplicate"
	}
	finalName := desired
	if status == "downloaded" {
		name, adopt, kind := e.selectFinalName(staging, desired, sha, 0)
		if kind != "" {
			return TitleUpdate{}, ErrTUDownloadsUnavailable
		}
		finalName = name
		if !adopt {
			if err := copyIntoStaging(source, staging, finalName, sha, size); err != nil {
				return TitleUpdate{}, ErrTUDownloadsUnavailable
			}
		}
	}
	res, err := e.idx.db.ExecContext(ctx, `INSERT INTO title_updates
	 (title_id,media_id,base_version,tu_number,raw_version,provider,provider_ref,name,size,
	  content_id,filename,sha256,status,verification,discovered_ms,downloaded_ms,verified_ms)
	 VALUES(?,?,?,?,?,'local-import',?,?,?,?,?,?,?,'verified',?,?,?)`,
		header.TitleID, header.MediaID, header.BaseVersion, header.TUNumber, header.TUNumber,
		sha, cleanField(header.Name, 256), size, header.ContentID, finalName, sha, status,
		now, now, now)
	if err != nil {
		return TitleUpdate{}, err
	}
	id, _ := res.LastInsertId()
	os.Remove(source)
	u, err := e.idx.titleUpdateByID(ctx, id)
	if err != nil {
		return TitleUpdate{}, err
	}
	return e.withCompatibility(ctx, u), nil
}

func (e *TitleUpdateEngine) withCompatibility(ctx context.Context, u TitleUpdate) TitleUpdate {
	titles, _, err := e.idx.tuCatalog(ctx)
	if err == nil {
		var bases []Item
		if d := titles[u.TitleID]; d != nil {
			bases = d.bases
		}
		u.Compatibility, u.CompatibilityReason = candidateCompatibility(bases, u)
	} else {
		u.Compatibility = "unknown"
	}
	return u
}

// copyIntoStaging copies source to a .part file in staging, verifies
// the copy hash, then atomically renames to the final name.
func copyIntoStaging(source, staging, finalName, wantSHA string, size int64) error {
	part, err := os.CreateTemp(staging, ".import-*.part")
	if err != nil {
		return err
	}
	partPath := part.Name()
	defer os.Remove(partPath)
	in, err := os.Open(source)
	if err != nil {
		part.Close()
		return err
	}
	hash := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(part, hash), io.LimitReader(in, size+1))
	in.Close()
	if copyErr == nil && (written != size || fmt.Sprintf("%x", hash.Sum(nil)) != wantSHA) {
		copyErr = ErrTUInvalid
	}
	if copyErr == nil {
		copyErr = part.Sync()
	}
	if err := part.Close(); copyErr == nil {
		copyErr = err
	}
	if copyErr != nil {
		return copyErr
	}
	if err := os.Rename(partPath, filepath.Join(staging, finalName)); err != nil {
		return err
	}
	syncDir(staging)
	return nil
}
