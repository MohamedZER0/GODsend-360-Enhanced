package library

import (
	"database/sql"
	"errors"
	"testing"
	"time"
)

// seedUnifiedJobs writes synthetic rows across all four job tables,
// respecting each table's one-active-job unique index.
func seedUnifiedJobs(t *testing.T, idx *Index) (now int64) {
	t.Helper()
	now = time.Now().UnixMilli()
	hour := int64(time.Hour / time.Millisecond)
	exec := func(query string, args ...any) int64 {
		t.Helper()
		res, err := idx.db.Exec(query, args...)
		if err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		id, _ := res.LastInsertId()
		return id
	}

	// Scans: one running (full), one completed, one US-spelled canceled,
	// one interrupted, one recently failed.
	exec(`INSERT INTO scan_jobs(full,status,started_ms,duration_ms,seen,error)
	 VALUES(1,'running',?,0,42,'')`, now-60_000)
	exec(`INSERT INTO scan_jobs(full,status,started_ms,duration_ms,seen,error)
	 VALUES(0,'completed',?,5000,228,'')`, now-2*hour)
	exec(`INSERT INTO scan_jobs(full,status,started_ms,duration_ms,seen,error)
	 VALUES(0,'canceled',?,1000,10,'')`, now-3*hour)
	exec(`INSERT INTO scan_jobs(full,status,started_ms,duration_ms,seen,error)
	 VALUES(1,'interrupted',?,0,7,'interrupted')`, now-4*hour)
	exec(`INSERT INTO scan_jobs(full,status,started_ms,duration_ms,seen,error)
	 VALUES(0,'failed',?,2000,0,'unavailable')`, now-30*60_000)

	// Artwork batch: one running with mixed items, one completed with
	// failures (retryable), one old failed.
	art := exec(`INSERT INTO metadata_jobs(mode,status,total,created_ms,started_ms)
	 VALUES('missing-covers','running',4,?,?)`, now-120_000, now-120_000)
	for _, item := range []struct{ title, name, status string }{
		{"11111111", "Done Game", "success"},
		{"22222222", "Partial Game", "partial"},
		{"33333333", "Bad Game", "failed"},
		{"44444444", "Current Game", "running"},
	} {
		exec(`INSERT INTO metadata_job_items(job_id,title_id,name,status) VALUES(?,?,?,?)`,
			art, item.title, item.name, item.status)
	}
	doneArt := exec(`INSERT INTO metadata_jobs(mode,status,total,created_ms,started_ms,finished_ms)
	 VALUES('all','completed',2,?,?,?)`, now-5*hour, now-5*hour, now-5*hour+60_000)
	exec(`INSERT INTO metadata_job_items(job_id,title_id,name,status) VALUES(?,'11111111','Done Game','success')`, doneArt)
	exec(`INSERT INTO metadata_job_items(job_id,title_id,name,status,error_kind) VALUES(?,'33333333','Bad Game','failed','provider_unavailable')`, doneArt)
	exec(`INSERT INTO metadata_jobs(mode,status,total,created_ms,started_ms,finished_ms,error)
	 VALUES('all','failed',1,?,?,?,'interrupted')`, now-72*hour, now-72*hour, now-72*hour)

	// Title updates: one paused download with byte progress, one
	// completed check, one recently failed check.
	tuDL := exec(`INSERT INTO title_update_jobs(kind,status,total,created_ms,started_ms)
	 VALUES('download','paused',2,?,?)`, now-90_000, now-90_000)
	exec(`INSERT INTO title_update_job_items(job_id,item_key,title_id,status,bytes_done,bytes_total)
	 VALUES(?,'a','11111111','success',1000,1000)`, tuDL)
	exec(`INSERT INTO title_update_job_items(job_id,item_key,title_id,status,bytes_done,bytes_total,speed_bps)
	 VALUES(?,'b','22222222','pending',500,1000,0)`, tuDL)
	tuCheck := exec(`INSERT INTO title_update_jobs(kind,status,total,created_ms,started_ms,finished_ms)
	 VALUES('check','completed',3,?,?,?)`, now-6*hour, now-6*hour, now-6*hour+30_000)
	for _, key := range []string{"a", "b", "c"} {
		exec(`INSERT INTO title_update_job_items(job_id,item_key,status) VALUES(?,?,'success')`, tuCheck, key)
	}
	exec(`INSERT INTO title_update_jobs(kind,status,total,created_ms,started_ms,finished_ms,error)
	 VALUES('check','failed',1,?,?,?,'items_failed')`, now-hour, now-hour, now-hour+1000)

	// Conversion: one running verify-enabled job with all bytes
	// accounted (stage verifying), one completed iso-download, one
	// cancelled conversion with a failed item.
	conv := exec(`INSERT INTO conversion_jobs(kind,route,status,verify,total,created_ms,started_ms)
	 VALUES('conversion','god-to-iso','running',1,1,?,?)`, now-45_000, now-45_000)
	exec(`INSERT INTO conversion_job_items(job_id,route,status,name,bytes_done,bytes_total,speed_bps)
	 VALUES(?,'god-to-iso','running','Example Game',2000,2000,0)`, conv)
	iso := exec(`INSERT INTO conversion_jobs(kind,route,status,verify,total,created_ms,started_ms,finished_ms)
	 VALUES('iso-download','iso-download','completed',1,1,?,?,?)`, now-7*hour, now-7*hour, now-7*hour+600_000)
	exec(`INSERT INTO conversion_job_items(job_id,route,status,name,bytes_done,bytes_total)
	 VALUES(?,'iso-download','completed','Example Game',5000,5000)`, iso)
	cancelled := exec(`INSERT INTO conversion_jobs(kind,route,status,verify,total,created_ms,started_ms,finished_ms)
	 VALUES('conversion','iso-to-god','cancelled',0,2,?,?,?)`, now-8*hour, now-8*hour, now-8*hour+10_000)
	exec(`INSERT INTO conversion_job_items(job_id,route,status,name) VALUES(?,'iso-to-god','failed','Bad Game')`, cancelled)
	exec(`INSERT INTO conversion_job_items(job_id,route,status,name) VALUES(?,'iso-to-god','skipped','Other Game')`, cancelled)
	return now
}

func unifiedByID(jobs []UnifiedJob) map[string]UnifiedJob {
	out := map[string]UnifiedJob{}
	for _, job := range jobs {
		out[job.ID] = job
	}
	return out
}

func TestUnifiedJobsAggregation(t *testing.T) {
	idx := openFixture(t, t.TempDir(), t.TempDir())
	seedUnifiedJobs(t, idx)

	jobs, err := idx.UnifiedJobs(t.Context(), UnifiedJobFilter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 14 {
		t.Fatalf("got %d jobs, want 14: %+v", len(jobs), jobs)
	}
	// Active first (running scan, running artwork, paused TU download,
	// running conversion), then newest first.
	for _, job := range jobs[:4] {
		if !unifiedActive(job.Status) {
			t.Fatalf("first jobs must be active, got %+v", jobs[:4])
		}
	}
	for i := 5; i < len(jobs); i++ {
		if jobs[i].CreatedMs > jobs[i-1].CreatedMs {
			t.Fatalf("terminal jobs not newest-first at %d: %+v", i, jobs)
		}
	}
	byID := unifiedByID(jobs)

	scan := byID["scan:1"]
	if scan.Type != "scan" || scan.Title != "Full library scan" || scan.Stage != "scanning" ||
		scan.Done != 42 || scan.Percent != -1 || scan.EtaSeconds != -1 ||
		len(scan.Actions) != 1 || scan.Actions[0] != "cancel" {
		t.Fatalf("running scan wrong: %+v", scan)
	}
	if got := byID["scan:3"].Status; got != "cancelled" {
		t.Fatalf("canceled not normalized: %q", got)
	}
	if got := byID["scan:2"]; got.Percent != 100 || got.FinishedMs != got.StartedMs+5000 || len(got.Actions) != 0 {
		t.Fatalf("completed scan wrong: %+v", got)
	}
	if got := byID["scan:4"]; got.Status != "interrupted" || got.Error != "interrupted" {
		t.Fatalf("interrupted scan must stay honest: %+v", got)
	}

	art := byID["artwork:1"]
	if art.Title != "Missing covers" || art.Stage != "fetching" || art.Total != 4 ||
		art.Done != 3 || art.Failed != 1 || art.Partial != 1 || art.Percent != 75 ||
		art.Current != "Current Game" {
		t.Fatalf("running artwork wrong: %+v", art)
	}
	if len(art.Actions) != 2 || art.Actions[0] != "pause" || art.Actions[1] != "cancel" {
		t.Fatalf("running artwork actions: %v", art.Actions)
	}
	if art.EtaSeconds < 0 {
		t.Fatalf("artwork eta should be estimated from item rate: %+v", art)
	}
	if got := byID["artwork:2"]; len(got.Actions) != 1 || got.Actions[0] != "retry-failed" {
		t.Fatalf("completed artwork with failures must offer retry: %+v", got)
	}

	dl := byID["tu-download:1"]
	if dl.Status != "paused" || dl.Stage != "paused" || dl.BytesDone != 1500 ||
		dl.BytesTotal != 2000 || dl.Percent != 75 || dl.SpeedBps != 0 {
		t.Fatalf("paused TU download wrong: %+v", dl)
	}
	if len(dl.Actions) != 2 || dl.Actions[0] != "resume" || dl.Actions[1] != "cancel" {
		t.Fatalf("paused TU download actions: %v", dl.Actions)
	}
	if got := byID["tu-check:2"]; got.Title != "Title update check" || got.Done != 3 || got.Percent != 100 {
		t.Fatalf("completed TU check wrong: %+v", got)
	}

	conv := byID["conversion:1"]
	if conv.Title != "Conversion: GOD to ISO" || conv.Stage != "verifying" ||
		conv.Current != "Example Game" || conv.Percent != 100 {
		t.Fatalf("running verify conversion wrong: %+v", conv)
	}
	if got := byID["iso-download:2"]; got.Type != "iso-download" || got.Title != "Original ISO download" || got.Percent != 100 {
		t.Fatalf("iso-download wrong: %+v", got)
	}
	if got := byID["conversion:3"]; got.Failed != 1 || got.Skipped != 1 ||
		len(got.Actions) != 1 || got.Actions[0] != "retry-failed" {
		t.Fatalf("cancelled conversion wrong: %+v", got)
	}
	for _, job := range jobs {
		if job.Actions == nil {
			t.Fatalf("actions must never be nil: %+v", job)
		}
		if job.ID == "" || job.NumericID < 1 {
			t.Fatalf("identity missing: %+v", job)
		}
	}
}

func TestUnifiedJobsFiltersAndLookup(t *testing.T) {
	idx := openFixture(t, t.TempDir(), t.TempDir())
	seedUnifiedJobs(t, idx)

	for filter, want := range map[UnifiedJobFilter]int{
		{Type: "scan"}:                            5,
		{Type: "artwork"}:                         3,
		{Type: "tu-check"}:                        2,
		{Type: "tu-download"}:                     1,
		{Type: "conversion"}:                      2,
		{Type: "iso-download"}:                    1,
		{Type: "verification"}:                    0, // no persistent verification jobs
		{Status: "running"}:                       3,
		{Status: "paused"}:                        1,
		{Status: "failed"}:                        3,
		{Status: "cancelled"}:                     2,
		{Status: "interrupted"}:                   1,
		{Status: "queued"}:                        0,
		{Type: "conversion", Status: "cancelled"}: 1,
		{Limit: 2}:                                2,
	} {
		jobs, err := idx.UnifiedJobs(t.Context(), filter)
		if err != nil {
			t.Fatalf("%+v: %v", filter, err)
		}
		if len(jobs) != want {
			t.Fatalf("%+v: got %d jobs, want %d (%+v)", filter, len(jobs), want, jobs)
		}
		for _, job := range jobs {
			if filter.Type != "" && job.Type != filter.Type {
				t.Fatalf("%+v returned wrong type %+v", filter, job)
			}
			if filter.Status != "" && job.Status != filter.Status {
				t.Fatalf("%+v returned wrong status %+v", filter, job)
			}
		}
	}
	for _, filter := range []UnifiedJobFilter{{Type: "bogus"}, {Status: "bogus"}} {
		if _, err := idx.UnifiedJobs(t.Context(), filter); !errors.Is(err, ErrUnifiedJobInvalid) {
			t.Fatalf("%+v: err = %v, want ErrUnifiedJobInvalid", filter, err)
		}
	}

	job, err := idx.UnifiedJob(t.Context(), "tu-download", 1)
	if err != nil || job.ID != "tu-download:1" {
		t.Fatalf("lookup: %+v, %v", job, err)
	}
	// Kind mismatch and absent rows are both not-found.
	for _, lookup := range []struct {
		typ string
		id  int64
	}{{"tu-check", 1}, {"conversion", 2}, {"scan", 999}, {"verification", 1}} {
		if _, err := idx.UnifiedJob(t.Context(), lookup.typ, lookup.id); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("lookup %+v: err = %v, want ErrNoRows", lookup, err)
		}
	}
	if _, err := idx.UnifiedJob(t.Context(), "bogus", 1); !errors.Is(err, ErrUnifiedJobInvalid) {
		t.Fatalf("bogus type lookup err = %v", err)
	}
}

func TestUnifiedJobsSummary(t *testing.T) {
	idx := openFixture(t, t.TempDir(), t.TempDir())
	seedUnifiedJobs(t, idx)

	summary, err := idx.UnifiedJobsSummary(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// Running: scan+artwork+conversion. Paused: TU download. Recent
	// failures (24h): scan + TU check; the 72h artwork failure is out.
	if summary.Total != 14 || summary.Running != 3 || summary.Paused != 1 ||
		summary.Active != 4 || summary.Queued != 0 || summary.Interrupted != 1 ||
		summary.FailedRecent != 2 {
		t.Fatalf("summary wrong: %+v", summary)
	}
	// Heavy: scan, conversion, TU download (artwork is not heavy).
	if summary.HeavyActive != 3 {
		t.Fatalf("heavy active = %d, want 3", summary.HeavyActive)
	}
	for typ, want := range map[string]int{
		"scan": 1, "artwork": 1, "tu-check": 0, "tu-download": 1,
		"conversion": 1, "iso-download": 0, "verification": 0,
	} {
		if got := summary.ActiveByType[typ]; got != want {
			t.Fatalf("activeByType[%s] = %d, want %d (%v)", typ, got, want, summary.ActiveByType)
		}
	}
}

func TestUnifiedJobsEmpty(t *testing.T) {
	idx := openFixture(t, t.TempDir(), t.TempDir())
	jobs, err := idx.UnifiedJobs(t.Context(), UnifiedJobFilter{})
	if err != nil || len(jobs) != 0 || jobs == nil {
		t.Fatalf("empty jobs = %+v, %v", jobs, err)
	}
	summary, err := idx.UnifiedJobsSummary(t.Context())
	if err != nil || summary.Total != 0 || len(summary.ActiveByType) != len(unifiedTypes) {
		t.Fatalf("empty summary = %+v, %v", summary, err)
	}
}
