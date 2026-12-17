package library

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func workerFixture(t *testing.T, x *Index) *Jobs {
	t.Helper()
	j, err := NewJobs(x)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(j.Close)
	return j
}

func finishJob(t *testing.T, j *Jobs, id int64) ScanJob {
	t.Helper()
	done := make(chan struct{})
	go func() { j.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("scan did not finish")
	}
	job, err := j.Job(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func runJob(t *testing.T, j *Jobs, o Options) ScanJob {
	t.Helper()
	job, err := j.Start(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	return finishJob(t, j, job.ID)
}

func TestJobBrowserDisconnectCancellationAndPrivacy(t *testing.T) {
	root := t.TempDir()
	putFixture(t, root, "game", syntheticHeader(2, 1))
	putFixture(t, root, "save", syntheticHeader(1, 1))
	putFixture(t, root, "profile", syntheticHeader(0x10000, 1))
	x := openFixture(t, t.TempDir(), root)
	j := workerFixture(t, x)
	for _, cancelJob := range []bool{false, true} {
		if cancelJob {
			putFixture(t, root, "new", syntheticHeader(2, 1))
		}
		request, disconnect := context.WithCancel(t.Context())
		ready, resume := make(chan struct{}), make(chan struct{})
		job, err := j.Start(request, Options{Full: true, Progress: func(r Report) {
			if r.Seen == 1 {
				close(ready)
				<-resume
			}
		}})
		disconnect()
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			close(resume)
			t.Fatal("worker stopped with browser")
		}
		if _, err = j.Start(t.Context(), Options{}); !errors.Is(err, ErrBusy) {
			t.Errorf("conflict: %v", err)
		}
		current, _, availability, _, err := j.Summary(t.Context())
		if err != nil || current == nil || current.ID != job.ID || availability != "available" {
			t.Errorf("summary %+v %s %v", current, availability, err)
		}
		if cancelJob && (!j.Cancel(job.ID) || j.Cancel(job.ID+1)) {
			t.Error("incorrect cancellation target")
		}
		close(resume)
		s := finishJob(t, j, job.ID)
		if cancelJob && s.Status != "canceled" || !cancelJob && (s.Status != "completed" || s.Seen != 1 || !s.Full) {
			t.Fatal(s)
		}
	}
	report, err := x.LastScan(t.Context())
	if err != nil || report.Generation != 1 || report.Seen != 3 {
		t.Fatal(report, err)
	}
}

func TestJobsMigrationAndRecovery(t *testing.T) {
	root, data := t.TempDir(), t.TempDir()
	putFixture(t, root, "game", syntheticHeader(2, 1))
	x := openFixture(t, data, root)
	mustScan(t, x, Options{})
	if _, err := x.db.Exec("DROP TABLE iso_candidates; DROP TABLE conversion_job_items; DROP TABLE conversion_jobs; DROP TABLE conversion_outputs; DROP TABLE title_update_job_items; DROP TABLE title_update_jobs; DROP TABLE title_updates; DROP TABLE title_update_checks; DROP TABLE metadata_job_items; DROP TABLE metadata_jobs; DROP TABLE artwork; DROP TABLE app_settings; DROP TABLE provider_config; DROP TABLE package_metadata; DROP TABLE title_metadata; DROP TABLE scan_jobs; PRAGMA user_version=2"); err != nil {
		t.Fatal(err)
	}
	x.Close()
	x = openFixture(t, data, root)
	j := workerFixture(t, x)
	a := runJob(t, j, Options{})
	if a.Status != "completed" {
		t.Fatal(a)
	}
	j.Close()
	if _, err := x.db.Exec("INSERT INTO scan_jobs(full,status,started_ms) VALUES(1,'running',1234)"); err != nil {
		t.Fatal(err)
	}
	x.Close()
	x = openFixture(t, data, root)
	j = workerFixture(t, x)
	history, err := j.Recent(t.Context())
	if err != nil || len(history) != 2 || history[0].Status != "interrupted" || history[1].ID != a.ID {
		t.Fatal(history, err)
	}
	current, last, _, _, err := j.Summary(t.Context())
	if err != nil || current != nil || last == nil || last.ID != a.ID {
		t.Fatal(current, last, err)
	}
	if r, err := x.LastScan(t.Context()); err != nil || r.Generation != 2 {
		t.Fatal(r, err)
	}
	if s := runJob(t, j, Options{}); s.Status != "completed" {
		t.Fatal(s)
	}
}

func TestJobsRequireDistinctConfirmations(t *testing.T) {
	root := filepath.Join(t.TempDir(), "source")
	putFixture(t, root, "game", syntheticHeader(2, 1))
	x := openFixture(t, t.TempDir(), root)
	j := workerFixture(t, x)
	if s := runJob(t, j, Options{}); s.Status != "completed" {
		t.Fatal(s)
	}
	if err := os.Rename(root, root+"-old"); err != nil {
		t.Fatal(err)
	}
	if s := runJob(t, j, Options{Full: true, AcceptMount: true, AllowEmpty: true}); s.Error != "unavailable" {
		t.Fatal(s)
	}
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	_, _, a, proof, err := j.Summary(t.Context())
	if err != nil || a != "changed" || proof == "" {
		t.Fatal(a, err)
	}
	if s := runJob(t, j, Options{Full: true, AllowEmpty: true}); s.Error != "mount_changed" {
		t.Fatal(s)
	}
	if e := os.Rename(root, root+"-second"); e != nil {
		t.Fatal(e)
	}
	if e := os.Mkdir(root, 0700); e != nil {
		t.Fatal(e)
	}
	if _, e := j.Start(t.Context(), Options{AcceptMount: true, MountConfirmation: proof}); !errors.Is(e, ErrMountChanged) {
		t.Fatal("accepted a different mount", e)
	}
	_, _, _, proof, err = j.Summary(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if s := runJob(t, j, Options{AcceptMount: true, MountConfirmation: proof}); s.Error != "empty_inventory" {
		t.Fatal(s)
	}
	if s := runJob(t, j, Options{}); s.Error != "mount_changed" {
		t.Fatal(s)
	}
	if r, err := x.LastScan(t.Context()); err != nil || r.Generation != 1 {
		t.Fatal(r, err)
	}
	if s := runJob(t, j, Options{AllowEmpty: true, AcceptMount: true, MountConfirmation: proof}); s.Status != "completed" {
		t.Fatal(s)
	}
}

func TestHeaderRevalidation(t *testing.T) {
	root := t.TempDir()
	putFixture(t, root, "game", syntheticHeader(2, 1))
	i := inventory(t, root)["game"]
	r, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	f, err := r.Open("game")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := i.checkHeader(r, f); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, "game"), filepath.Join(root, "moved")); err != nil {
		t.Fatal(err)
	}
	putFixture(t, root, "game", syntheticHeader(2, 1))
	if err := i.checkHeader(r, f); !errors.Is(err, ErrSourceChanged) {
		t.Fatal(err)
	}
}
