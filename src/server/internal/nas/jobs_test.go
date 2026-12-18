package nas

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"godsend/services/library"
)

// unifiedJobsFixture wires the unified Jobs routes over a real index and
// engines with no providers configured, then seeds synthetic job rows
// directly in the catalog (after engine construction, so restart
// reconciliation does not rewrite the seeded states).
func unifiedJobsFixture(t *testing.T) http.Handler {
	t.Helper()
	dataDir, root := t.TempDir(), t.TempDir()
	idx, err := library.Open(dataDir, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { idx.Close() })
	scans, err := newJobs(idx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(scans.close)
	batch, err := library.NewBatchEngine(idx,
		func(ctx context.Context) ([]library.BatchProvider, error) { return nil, nil },
		library.BatchEngineOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(batch.Close)
	tu, err := library.NewTitleUpdateEngine(idx,
		func(ctx context.Context) ([]library.TitleUpdateProvider, error) { return nil, nil },
		library.TitleUpdateEngineOptions{DownloadsDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tu.Close)
	conversion, err := library.NewConversionEngine(idx, nil,
		library.ConversionEngineOptions{
			WorkspaceDir: t.TempDir(), OutputDir: t.TempDir(), DownloadsDir: t.TempDir(),
		})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conversion.Close)

	db, err := sql.Open("sqlite3",
		"file:"+filepath.Join(dataDir, "library-index", "catalog.sqlite")+
			"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UnixMilli()
	seed := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("seed %s: %v", query, err)
		}
	}
	seed(`INSERT INTO scan_jobs(id,full,status,started_ms,duration_ms,seen)
	 VALUES(1,0,'completed',?,1000,10)`, now-3600_000)
	seed(`INSERT INTO metadata_jobs(id,mode,status,total,created_ms,started_ms)
	 VALUES(1,'missing-covers','paused',2,?,?)`, now-60_000, now-60_000)
	seed(`INSERT INTO metadata_job_items(job_id,title_id,name,status)
	 VALUES(1,'11111111','Example Game','success')`)
	seed(`INSERT INTO metadata_job_items(job_id,title_id,name,status)
	 VALUES(1,'22222222','Other Game','pending')`)
	seed(`INSERT INTO title_update_jobs(id,kind,status,total,created_ms,started_ms)
	 VALUES(1,'download','paused',1,?,?)`, now-50_000, now-50_000)
	seed(`INSERT INTO title_update_job_items(job_id,item_key,title_id,status,bytes_done,bytes_total)
	 VALUES(1,'a','11111111','pending',250,1000)`)
	seed(`INSERT INTO title_update_jobs(id,kind,status,total,created_ms,started_ms,finished_ms)
	 VALUES(2,'check','completed',1,?,?,?)`, now-7200_000, now-7200_000, now-7200_000+1000)
	seed(`INSERT INTO conversion_jobs(id,kind,route,status,verify,total,created_ms,started_ms)
	 VALUES(1,'conversion','god-to-iso','paused',1,1,?,?)`, now-40_000, now-40_000)
	seed(`INSERT INTO conversion_job_items(job_id,route,status,name,bytes_done,bytes_total)
	 VALUES(1,'god-to-iso','pending','Example Game',0,2000)`)
	seed(`INSERT INTO conversion_jobs(id,kind,route,status,verify,total,created_ms,started_ms,finished_ms,error)
	 VALUES(2,'iso-download','iso-download','failed',0,1,?,?,?,'download_failed')`,
		now-1800_000, now-1800_000, now-1800_000+1000)

	mux := http.NewServeMux()
	registerUnifiedJobs(mux, idx, scans, batch, tu, conversion)
	return mux
}

func unifiedDo(t *testing.T, mux http.Handler, method, path, body string, status int) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if method == "POST" {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != status {
		t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
	}
	return w
}

func TestUnifiedJobsListAndSummary(t *testing.T) {
	mux := unifiedJobsFixture(t)

	w := unifiedDo(t, mux, "GET", "/api/v1/jobs", "", 200)
	var list struct {
		Jobs    []unifiedJobDTO   `json:"jobs"`
		Summary unifiedSummaryDTO `json:"summary"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Jobs) != 6 {
		t.Fatalf("got %d jobs: %s", len(list.Jobs), w.Body.String())
	}
	// Paused (active) jobs first, newest first within the group.
	if list.Jobs[0].ID != "conversion:1" || list.Jobs[1].ID != "tu-download:1" ||
		list.Jobs[2].ID != "artwork:1" {
		t.Fatalf("active ordering wrong: %+v", list.Jobs[:3])
	}
	byID := map[string]unifiedJobDTO{}
	for _, job := range list.Jobs {
		byID[job.ID] = job
		if job.Actions == nil {
			t.Fatalf("actions must not be null: %+v", job)
		}
	}
	if got := byID["tu-download:1"]; got.Percent != 25 || got.BytesDone != 250 ||
		len(got.Actions) != 2 || got.Actions[0] != "resume" {
		t.Fatalf("tu-download DTO wrong: %+v", got)
	}
	if got := byID["iso-download:2"]; got.Status != "failed" || got.Error != "download_failed" {
		t.Fatalf("iso-download DTO wrong: %+v", got)
	}
	if list.Summary.Total != 6 || list.Summary.Active != 3 || list.Summary.Paused != 3 ||
		list.Summary.HeavyActive != 2 || list.Summary.FailedRecent != 1 ||
		list.Summary.FailedRecentWindowHrs != 24 {
		t.Fatalf("summary wrong: %+v", list.Summary)
	}
	if list.Summary.ActiveByType["artwork"] != 1 || list.Summary.ActiveByType["verification"] != 0 {
		t.Fatalf("activeByType wrong: %v", list.Summary.ActiveByType)
	}

	w = unifiedDo(t, mux, "GET", "/api/v1/jobs/summary", "", 200)
	var summary unifiedSummaryDTO
	if err := json.Unmarshal(w.Body.Bytes(), &summary); err != nil || summary.Total != 6 {
		t.Fatalf("summary endpoint: %+v %v", summary, err)
	}

	for path, want := range map[string]int{
		"/api/v1/jobs?type=scan":                     1,
		"/api/v1/jobs?type=verification":             0,
		"/api/v1/jobs?status=paused":                 3,
		"/api/v1/jobs?type=conversion&status=paused": 1,
		"/api/v1/jobs?limit=2":                       2,
	} {
		w = unifiedDo(t, mux, "GET", path, "", 200)
		var filtered struct {
			Jobs []unifiedJobDTO `json:"jobs"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &filtered); err != nil {
			t.Fatal(err)
		}
		if len(filtered.Jobs) != want {
			t.Fatalf("%s: got %d jobs, want %d", path, len(filtered.Jobs), want)
		}
	}
	for _, path := range []string{
		"/api/v1/jobs?type=bogus", "/api/v1/jobs?status=bogus",
		"/api/v1/jobs?limit=0", "/api/v1/jobs?limit=201", "/api/v1/jobs?limit=x",
	} {
		unifiedDo(t, mux, "GET", path, "", 400)
	}
}

func TestUnifiedJobsActionDispatch(t *testing.T) {
	mux := unifiedJobsFixture(t)
	post := func(path string, status int) *httptest.ResponseRecorder {
		return unifiedDo(t, mux, "POST", path, "{}", status)
	}

	// Cancel dispatches to each owning engine.
	for _, path := range []string{
		"/api/v1/jobs/artwork/1/cancel",
		"/api/v1/jobs/conversion/1/cancel",
	} {
		w := post(path, 202)
		var job unifiedJobDTO
		if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil {
			t.Fatal(err)
		}
		if job.Status != "cancelled" {
			t.Fatalf("%s: status %q, want cancelled", path, job.Status)
		}
	}
	// Resume with no provider configured is refused by the TU engine.
	w := post("/api/v1/jobs/tu-download/1/resume", 409)
	if !strings.Contains(w.Body.String(), "provider_disabled") {
		t.Fatalf("resume without provider: %s", w.Body.String())
	}
	// Pause a paused job: invalid transition from the engine.
	post("/api/v1/jobs/tu-download/1/pause", 409)
	// Scans support cancel only, and only while actually running.
	post("/api/v1/jobs/scan/1/pause", 409)
	post("/api/v1/jobs/scan/1/cancel", 409)
	// Kind mismatch never dispatches into the wrong job.
	post("/api/v1/jobs/tu-check/1/cancel", 404)
	post("/api/v1/jobs/iso-download/1/cancel", 404)
	// Absent jobs, including the (currently empty) verification type.
	post("/api/v1/jobs/artwork/999/cancel", 404)
	post("/api/v1/jobs/verification/1/cancel", 404)
	// Malformed type/action/id.
	post("/api/v1/jobs/bogus/1/cancel", 400)
	post("/api/v1/jobs/artwork/1/explode", 400)
	post("/api/v1/jobs/artwork/x/cancel", 400)
	post("/api/v1/jobs/artwork/0/cancel", 400)
	// Retry-failed with nothing failed is an invalid transition.
	post("/api/v1/jobs/tu-check/2/retry-failed", 409)
}
