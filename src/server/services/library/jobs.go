package library

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"sync"
	"time"
)

// ScanJob contains no private paths or raw errors. Seen counts only nonsensitive
// packages. A completed row is committed in the same transaction as its catalog.
type ScanJob struct {
	ID         int64
	Full       bool
	Status     string
	Started    time.Time
	DurationMS int64
	Seen       int
	Error      string
	mount      string
}

type Jobs struct {
	proofKey [32]byte
	index    *Index
	mu       sync.Mutex
	active   int64
	cancel   context.CancelFunc
	closed   bool
	wg       sync.WaitGroup
	// onScanComplete, when set, runs in its own goroutine after a scan
	// commits successfully (used for opt-in auto-retrieve-missing).
	onScanComplete func()
}

// SetScanCompleteHook registers a callback for successful scan completion.
func (j *Jobs) SetScanCompleteHook(fn func()) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.onScanComplete = fn
}

// NewJobs requires exclusive ownership of the service data directory. Only
// the server calls this after locking it. A CLI opening an index must never
// reset another worker's active job.
func NewJobs(x *Index) (*Jobs, error) {
	_, err := x.db.Exec("UPDATE scan_jobs SET status='interrupted',error='interrupted' WHERE status='running'")
	if err != nil {
		return nil, err
	}
	j := &Jobs{index: x}
	rand.Read(j.proofKey[:])
	return j, nil
}

// An authenticated browser confirms the particular replacement it observed.
// The opaque challenge never reveals a filesystem identifier.
func (j *Jobs) proof(mount string) string {
	h := hmac.New(sha256.New, j.proofKey[:])
	h.Write([]byte(mount))
	return hex.EncodeToString(h.Sum(nil))
}

func (j *Jobs) Close() {
	j.mu.Lock()
	j.closed = true
	if j.cancel != nil {
		j.cancel()
	}
	j.mu.Unlock()
	j.wg.Wait()
}

func (j *Jobs) Start(ctx context.Context, o Options) (ScanJob, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	x := j.index
	if j.closed || !x.scan.TryLock() {
		return ScanJob{}, ErrBusy
	}
	job := ScanJob{Full: o.Full, Started: time.Now().UTC().Truncate(time.Millisecond), Status: "running"}
	if o.AcceptMount {
		// Bind one explicit acceptance to the exact mount present at submission.
		if st, e := os.Lstat(x.root); e == nil && st.IsDir() {
			job.mount = fileIdentity(st)
			if job.mount == "" || !hmac.Equal([]byte(o.MountConfirmation), []byte(j.proof(job.mount))) {
				x.scan.Unlock()
				return ScanJob{}, ErrMountChanged
			}
		}
	}
	// The submission itself must also survive client disconnects. Otherwise
	// SQLite can commit an INSERT before the request loses its RETURNING row.
	if err := ctx.Err(); err != nil {
		x.scan.Unlock()
		return ScanJob{}, err
	}
	submit, done := context.WithTimeout(context.Background(), 10*time.Second)
	defer done()
	err := x.db.QueryRowContext(submit, "INSERT INTO scan_jobs(full,status,started_ms) VALUES(?,'running',?) RETURNING id", o.Full, job.Started.UnixMilli()).Scan(&job.ID)
	if err != nil {
		x.scan.Unlock()
		return ScanJob{}, err
	}
	worker, cancel := context.WithCancel(context.Background())
	j.active, j.cancel = job.ID, cancel
	j.wg.Add(1)
	go j.run(worker, job, o)
	return job, nil
}

func (j *Jobs) run(ctx context.Context, job ScanJob, o Options) {
	defer j.wg.Done()
	defer func() {
		j.mu.Lock()
		j.cancel()
		j.active, j.cancel = 0, nil
		j.index.scan.Unlock()
		j.mu.Unlock()
	}()
	progress := o.Progress
	last := job.Started
	o.Progress = func(r Report) {
		if progress != nil {
			progress(r)
		}
		if time.Since(last) >= 500*time.Millisecond {
			// Best-effort checkpoint. Do not hold a transaction across the walk.
			_ = job.save(ctx, j.index.db, "running", "")
			last = time.Now()
		}
	}
	_, err := j.index.scanLocked(ctx, o, &job)
	if err == nil {
		j.mu.Lock()
		hook := j.onScanComplete
		j.mu.Unlock()
		if hook != nil {
			go hook()
		}
		return
	}
	status, code := "failed", "scan_failed"
	switch {
	case ctx.Err() != nil:
		status, code = "canceled", ""
	case errors.Is(err, ErrMountChanged):
		code = "mount_changed"
	case errors.Is(err, ErrUnavailable):
		code = "unavailable"
	case errors.Is(err, ErrSourceChanged):
		code = "source_changed"
	case errors.Is(err, ErrEmpty):
		code = "empty_inventory"
	case errors.Is(err, ErrBusy):
		code = "busy"
	}
	// The work context is canceled on shutdown. Record the terminal state
	// independently. A crash or database failure leaves recovery to NewJobs.
	_ = job.save(context.Background(), j.index.db, status, code)
}

type jobWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (s ScanJob) save(ctx context.Context, w jobWriter, status, code string) error {
	res, err := w.ExecContext(ctx, "UPDATE scan_jobs SET duration_ms=?,seen=?,status=?,error=? WHERE id=? AND status='running'", max(0, time.Since(s.Started).Milliseconds()), s.Seen, status, code, s.ID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return ErrBusy
	}
	return nil
}

// Cancel requests cancellation. The caller polls for the final state, since
// a commit already in progress may win the race with cancellation.
func (j *Jobs) Cancel(id int64) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if id != j.active || j.cancel == nil {
		return false
	}
	j.cancel()
	return true
}

const selectJobs = "SELECT id,full,status,started_ms,duration_ms,seen,error FROM scan_jobs "

func readJob(row interface{ Scan(...any) error }) (ScanJob, error) {
	var s ScanJob
	var start int64
	err := row.Scan(&s.ID, &s.Full, &s.Status, &start, &s.DurationMS, &s.Seen, &s.Error)
	s.Started = time.UnixMilli(start).UTC()
	if s.Status == "running" {
		s.DurationMS = max(0, time.Since(s.Started).Milliseconds())
	}
	return s, err
}

func (j *Jobs) Job(ctx context.Context, id int64) (ScanJob, error) {
	return readJob(j.index.db.QueryRowContext(ctx, selectJobs+"WHERE id=?", id))
}

func (j *Jobs) Recent(ctx context.Context) ([]ScanJob, error) {
	rows, err := j.index.db.QueryContext(ctx, selectJobs+"ORDER BY id DESC LIMIT 100")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []ScanJob
	for rows.Next() {
		s, err := readJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, s)
	}
	return jobs, rows.Err()
}

func (j *Jobs) Summary(ctx context.Context) (current, last *ScanJob, availability, confirmation string, err error) {
	tx, err := j.index.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, "", "", err
	}
	defer tx.Rollback()
	for _, status := range []string{"running", "completed"} {
		s, e := readJob(tx.QueryRowContext(ctx, selectJobs+"WHERE status=? ORDER BY id DESC LIMIT 1", status))
		if errors.Is(e, sql.ErrNoRows) {
			continue
		}
		if e != nil {
			return nil, nil, "", "", e
		}
		if status == "running" {
			current = &s
		} else {
			last = &s
		}
	}
	var mount string
	if err = tx.QueryRowContext(ctx, "SELECT mount FROM catalog").Scan(&mount); err != nil {
		return nil, nil, "", "", err
	}
	if err = tx.Commit(); err != nil {
		return nil, nil, "", "", err
	}
	st, e := os.Lstat(j.index.root)
	switch {
	case e != nil || !st.IsDir():
		availability = "unavailable"
	case mount != "" && mount != fileIdentity(st):
		availability = "changed"
		confirmation = j.proof(fileIdentity(st))
	default:
		availability = "available"
	}
	return
}
