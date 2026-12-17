package library

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Synthetic fixtures only, reusing the conversion core's hand-built
// XDVDFS partition. No real game data.

type conversionFixture struct {
	idx       *Index
	engine    *ConversionEngine
	root      string
	workspace string
	output    string
	downloads string
	ids       map[string]int64 // kind -> package id
}

func setupConversion(t *testing.T, resolve func(ctx context.Context) (CompressatoriumClient, error), tweak func(*ConversionEngineOptions)) *conversionFixture {
	t.Helper()
	root := t.TempDir()
	// ISO source.
	putFixture(t, root, "disc.iso", convTestPartition(convTestISOOptions{}))
	// GOD source: convert the synthetic ISO with the core and place
	// the package in Aurora layout.
	godDest := t.TempDir()
	isoPath := filepath.Join(root, "disc.iso")
	_, godResult := convTestConvert(t, convTestISOSource(isoPath), RouteISOToGOD)
	_ = godDest
	// convTestConvert used its own dest; redo into a known dir.
	godWork := filepath.Join(t.TempDir(), "god")
	if err := os.Mkdir(godWork, 0755); err != nil {
		t.Fatal(err)
	}
	result, err := Convert(t.Context(), convTestISOSource(isoPath), RouteISOToGOD, godWork, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = godResult
	for _, rel := range result.Paths {
		data, err := os.ReadFile(filepath.Join(godWork, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		putFixture(t, root, "4E4D080B/00007000/"+filepath.Base(rel), data)
		if strings.HasSuffix(rel, ".data/Data0000") || strings.Contains(rel, ".data/") {
			// Segment: place under <media>.data/
			seg := filepath.Base(rel)
			target := filepath.Join(root, "4E4D080B", "00007000", "0ABC1234.data", seg)
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(target, data, 0444); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Remove the flat segment copy if one was written next to the header.
	_ = os.Remove(filepath.Join(root, "4E4D080B", "00007000", "Data0000"))
	// Extracted XEX source.
	putFixture(t, root, "Extracted Game/default.xex", convTestXEX())
	putFixture(t, root, "Extracted Game/data.bin", convTestDataBin())

	idx := openFixture(t, t.TempDir(), root)
	mustScan(t, idx, Options{})
	f := &conversionFixture{
		idx: idx, root: root,
		workspace: t.TempDir(), output: t.TempDir(), downloads: t.TempDir(),
		ids: map[string]int64{},
	}
	page, err := idx.Browse(t.Context(), Filter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range page.Items {
		if _, ok := f.ids[item.Kind]; !ok {
			f.ids[item.Kind] = item.ID
		}
	}
	for _, kind := range []string{"iso", "god", "xex"} {
		if f.ids[kind] == 0 {
			t.Fatalf("fixture missing %s package: %+v", kind, page.Items)
		}
	}
	opts := ConversionEngineOptions{
		WorkspaceDir: f.workspace, OutputDir: f.output, DownloadsDir: f.downloads,
		PollInterval: 5 * time.Millisecond,
	}
	if tweak != nil {
		tweak(&opts)
	}
	engine, err := NewConversionEngine(idx, resolve, opts)
	if err != nil {
		t.Fatal(err)
	}
	f.engine = engine
	t.Cleanup(engine.Close)
	return f
}

func (f *conversionFixture) waitJob(t *testing.T, id int64) ConversionJob {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		job, err := f.engine.Job(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		switch job.Status {
		case "completed", "failed", "cancelled":
			return job
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("job %d stuck", id)
	return ConversionJob{}
}

func TestConversionMigrationV7ToV8(t *testing.T) {
	root, data := t.TempDir(), t.TempDir()
	putFixture(t, root, "a", []byte{1})
	x := openFixture(t, data, root)
	var version int
	if err := x.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 8 {
		t.Fatalf("version=%d err=%v", version, err)
	}
	// Seed data, roll the schema back to a true schema-7 shape
	// (drop schema-8 columns/table, user_version=7), then reopen and
	// verify the 7->8 upgrade preserves rows/settings/artwork.
	if _, err := x.db.Exec(`INSERT INTO app_settings(key,value) VALUES('conversion_concurrency','2');
	 INSERT INTO artwork(title_id,kind,content_type,size,sha256,width,height,file_name,created_ms,fetched_ms)
	 VALUES('4E4D080B','cover','image/jpeg',3,'abc',1,1,'a.jpg',1,1);
	 INSERT INTO conversion_outputs(name,format,route,title_id,size,sha256,created_ms)
	 VALUES('game.zar','zar','iso-to-zar','4E4D080B',10,'def',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := x.db.Exec(`DROP TABLE iso_candidates;
	 ALTER TABLE conversion_job_items DROP COLUMN stage;
	 ALTER TABLE conversion_job_items DROP COLUMN source_output_id;
	 ALTER TABLE conversion_job_items DROP COLUMN provider;
	 ALTER TABLE conversion_outputs DROP COLUMN game_name;
	 ALTER TABLE conversion_outputs DROP COLUMN edition;
	 ALTER TABLE conversion_outputs DROP COLUMN region;
	 ALTER TABLE conversion_outputs DROP COLUMN parent_output_id;
	 ALTER TABLE conversion_outputs DROP COLUMN source_format;
	 ALTER TABLE conversion_outputs DROP COLUMN state;
	 ALTER TABLE conversion_outputs DROP COLUMN verified_ms;
	 PRAGMA user_version=7`); err != nil {
		t.Fatal(err)
	}
	x.Close()
	x = openFixture(t, data, root)
	if err := x.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 8 {
		t.Fatalf("after 7->8 upgrade version=%d err=%v", version, err)
	}
	var setting, state string
	if err := x.db.QueryRow("SELECT value FROM app_settings WHERE key='conversion_concurrency'").Scan(&setting); err != nil || setting != "2" {
		t.Fatalf("setting lost: %q %v", setting, err)
	}
	if err := x.db.QueryRow("SELECT state FROM conversion_outputs WHERE name='game.zar'").Scan(&state); err != nil || state != "present" {
		t.Fatalf("output row/state: %q %v", state, err)
	}
	var artwork int
	if err := x.db.QueryRow("SELECT count(*) FROM artwork").Scan(&artwork); err != nil || artwork != 1 {
		t.Fatalf("artwork lost: %d %v", artwork, err)
	}
	// True v6 -> v8 upgrade path.
	if _, err := x.db.Exec("DROP TABLE iso_candidates; DROP TABLE conversion_job_items; DROP TABLE conversion_jobs; DROP TABLE conversion_outputs; PRAGMA user_version=6"); err != nil {
		t.Fatal(err)
	}
	x.Close()
	x = openFixture(t, data, root)
	if err := x.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 8 {
		t.Fatalf("after upgrade version=%d err=%v", version, err)
	}
	for _, table := range []string{"conversion_jobs", "conversion_job_items", "conversion_outputs", "iso_candidates"} {
		var name string
		if err := x.db.QueryRow("SELECT name FROM sqlite_master WHERE type='table' AND name=?", table).Scan(&name); err != nil {
			t.Fatalf("table %s missing after upgrade: %v", table, err)
		}
	}
	for _, col := range []string{"stage", "source_output_id", "provider"} {
		var name string
		if err := x.db.QueryRow("SELECT name FROM pragma_table_info('conversion_job_items') WHERE name=?", col).Scan(&name); err != nil {
			t.Fatalf("column %s missing: %v", col, err)
		}
	}
	// Settings/artwork seeded before the v6 rollback survive.
	if err := x.db.QueryRow("SELECT value FROM app_settings WHERE key='conversion_concurrency'").Scan(&setting); err != nil || setting != "2" {
		t.Fatalf("setting lost in upgrade: %q %v", setting, err)
	}
}

func TestConversionSourcesPlanAndJob(t *testing.T) {
	f := setupConversion(t, nil, nil)
	sources, err := f.engine.Sources(t.Context(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	var isoSource *ConversionSourceInfo
	for n := range sources {
		if sources[n].Kind == "iso" {
			isoSource = &sources[n]
		}
	}
	if isoSource == nil || isoSource.TitleID != "4E4D080B" || isoSource.MediaID != "0ABC1234" ||
		isoSource.Format != "iso-original" || len(isoSource.Routes) != 4 {
		t.Fatalf("iso source wrong: %+v", isoSource)
	}
	if filtered, err := f.engine.Sources(t.Context(), "", "zar"); err != nil || len(filtered) != 0 {
		t.Fatalf("zar filter: %v %v", filtered, err)
	}
	if _, err := f.engine.Sources(t.Context(), "", "bogus"); !errors.Is(err, ErrConversionInvalid) {
		t.Fatalf("bogus format: %v", err)
	}

	plan, err := f.engine.Plan(t.Context(), []int64{f.ids["iso"]}, RouteISOToGOD)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Items) != 1 || plan.Items[0].Conflict != "" ||
		plan.Items[0].OutputName != "4E4D080B/00007000/0ABC1234" ||
		plan.Items[0].EstimatedBytes <= 0 || plan.Destination != "/output" {
		t.Fatalf("plan wrong: %+v", plan)
	}
	// Kind mismatch is a plan conflict, not an error.
	mismatch, err := f.engine.Plan(t.Context(), []int64{f.ids["god"]}, RouteISOToGOD)
	if err != nil || mismatch.Items[0].Conflict == "" {
		t.Fatalf("mismatch plan: %+v %v", mismatch, err)
	}
	if _, err := f.engine.Plan(t.Context(), []int64{f.ids["iso"]}, "bogus-route"); !errors.Is(err, ErrConversionInvalidRoute) {
		t.Fatalf("bogus route: %v", err)
	}
	if _, err := f.engine.Plan(t.Context(), []int64{f.ids["iso"]}, RouteISOToZAR); !errors.Is(err, ErrConversionRouteUnavailable) {
		t.Fatalf("zar without provider: %v", err)
	}

	job, err := f.engine.Start(t.Context(), []int64{f.ids["iso"]}, RouteISOToGOD, true)
	if err != nil {
		t.Fatal(err)
	}
	job = f.waitJob(t, job.ID)
	if job.Status != "completed" || job.Completed != 1 || job.Percent != 100 {
		t.Fatalf("job wrong: %+v", job)
	}
	header := filepath.Join(f.output, "4E4D080B", "00007000", "0ABC1234")
	if _, err := os.Stat(header); err != nil {
		t.Fatalf("output header missing: %v", err)
	}
	if _, err := os.Stat(header + ".data/Data0000"); err != nil {
		t.Fatalf("output segment missing: %v", err)
	}
	items, err := f.engine.JobItems(t.Context(), job.ID)
	if err != nil || len(items) != 1 || items[0].Status != "completed" ||
		items[0].SHA256 == "" || items[0].OutputFormat != "god" || items[0].Attempts != 1 {
		t.Fatalf("items wrong: %+v %v", items, err)
	}
	outputs, err := f.engine.Outputs(t.Context(), 10)
	if err != nil || len(outputs) != 1 || outputs[0].Format != "god" ||
		outputs[0].Name != "4E4D080B/00007000/0ABC1234" || !outputs[0].Verified {
		t.Fatalf("outputs wrong: %+v %v", outputs, err)
	}
	summary, err := f.engine.Summary(t.Context())
	if err != nil || !summary.WorkspaceAvailable || !summary.OutputAvailable ||
		summary.Stats.Outputs != 1 || summary.Stats.Completed != 1 {
		t.Fatalf("summary wrong: %+v %v", summary, err)
	}
	// Workspace temp is cleaned up.
	if entries, _ := os.ReadDir(filepath.Join(f.workspace, "conversion")); len(entries) != 0 {
		t.Fatalf("workspace temp left behind: %v", entries)
	}
	// Title view combines sources and previous results.
	titleSources, previous, err := f.engine.TitleSources(t.Context(), "4E4D080B")
	if err != nil || len(titleSources) < 3 || len(previous) != 1 {
		t.Fatalf("title view: %d sources %d previous %v", len(titleSources), len(previous), err)
	}
}

func TestConversionPlanConflictBlocksStart(t *testing.T) {
	f := setupConversion(t, nil, nil)
	existing := filepath.Join(f.output, "4E4D080B-0ABC1234-reconstructed.iso")
	if err := os.WriteFile(existing, []byte("keep me"), 0644); err != nil {
		t.Fatal(err)
	}
	plan, err := f.engine.Plan(t.Context(), []int64{f.ids["god"]}, RouteGODToISO)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Items[0].Conflict == "" || len(plan.Warnings) == 0 {
		t.Fatalf("expected conflict + reconstructed warning: %+v", plan)
	}
	if _, err := f.engine.Start(t.Context(), []int64{f.ids["god"]}, RouteGODToISO, false); !errors.Is(err, ErrConversionOutputConflict) {
		t.Fatalf("start with conflict: %v", err)
	}
	data, _ := os.ReadFile(existing)
	if string(data) != "keep me" {
		t.Fatal("existing output was overwritten")
	}
}

func TestConversionGodToISOAndXexToXiso(t *testing.T) {
	f := setupConversion(t, nil, nil)
	job, err := f.engine.Start(t.Context(), []int64{f.ids["god"]}, RouteGODToISO, true)
	if err != nil {
		t.Fatal(err)
	}
	if job = f.waitJob(t, job.ID); job.Status != "completed" {
		items, _ := f.engine.JobItems(t.Context(), job.ID)
		t.Fatalf("god-to-iso job: %+v items %+v", job, items)
	}
	outputs, _ := f.engine.Outputs(t.Context(), 10)
	if len(outputs) != 1 || outputs[0].Format != "iso-reconstructed" ||
		!strings.HasSuffix(outputs[0].Name, "-reconstructed.iso") {
		t.Fatalf("reconstructed output wrong: %+v", outputs)
	}
	job, err = f.engine.Start(t.Context(), []int64{f.ids["xex"]}, RouteXEXToXISO, true)
	if err != nil {
		t.Fatal(err)
	}
	if job = f.waitJob(t, job.ID); job.Status != "completed" {
		items, _ := f.engine.JobItems(t.Context(), job.ID)
		t.Fatalf("xex-to-xiso job: %+v items %+v", job, items)
	}
	outputs, _ = f.engine.Outputs(t.Context(), 10)
	if len(outputs) != 2 || outputs[0].Format != "xiso-trimmed" {
		t.Fatalf("xiso output wrong: %+v", outputs)
	}
}

func TestConversionRestartReconciliationAndRetry(t *testing.T) {
	f := setupConversion(t, nil, nil)
	// Simulate a crashed process: running job + running item.
	res, err := f.idx.db.Exec(`INSERT INTO conversion_jobs(route,status,total,created_ms,started_ms)
	 VALUES('iso-to-god','running',1,1,1)`)
	if err != nil {
		t.Fatal(err)
	}
	jobID, _ := res.LastInsertId()
	if _, err := f.idx.db.Exec(`INSERT INTO conversion_job_items(job_id,package_id,route,status,name,source_kind)
	 VALUES(?,?,'iso-to-god','running','disc.iso','iso')`, jobID, f.ids["iso"]); err != nil {
		t.Fatal(err)
	}
	engine, err := NewConversionEngine(f.idx, nil, ConversionEngineOptions{
		WorkspaceDir: f.workspace, OutputDir: f.output, DownloadsDir: f.downloads,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	job, err := engine.Job(t.Context(), jobID)
	if err != nil || job.Status != "interrupted" || job.Queued != 1 || job.Running != 0 {
		t.Fatalf("reconciled job wrong: %+v %v", job, err)
	}
	// Resume completes it.
	if _, err := engine.Resume(t.Context(), jobID); err != nil {
		t.Fatal(err)
	}
	f.engine = engine
	if job = f.waitJob(t, jobID); job.Status != "completed" {
		t.Fatalf("resumed job: %+v", job)
	}
	// Cancel a paused job skips pending items.
	res, err = f.idx.db.Exec(`INSERT INTO conversion_jobs(route,status,total,created_ms)
	 VALUES('iso-to-xex','paused',1,1)`)
	if err != nil {
		t.Fatal(err)
	}
	pausedID, _ := res.LastInsertId()
	if _, err := f.idx.db.Exec(`INSERT INTO conversion_job_items(job_id,package_id,route,status)
	 VALUES(?,?,'iso-to-xex','pending')`, pausedID, f.ids["iso"]); err != nil {
		t.Fatal(err)
	}
	job, err = engine.Cancel(t.Context(), pausedID)
	if err != nil || job.Status != "cancelled" || job.Skipped != 1 {
		t.Fatalf("cancelled job: %+v %v", job, err)
	}
	// Retry-failed reruns a failed item.
	res, err = f.idx.db.Exec(`INSERT INTO conversion_jobs(route,status,total,created_ms,finished_ms,error)
	 VALUES('iso-to-xiso','failed',1,1,2,'items_failed')`)
	if err != nil {
		t.Fatal(err)
	}
	failedID, _ := res.LastInsertId()
	if _, err := f.idx.db.Exec(`INSERT INTO conversion_job_items(job_id,package_id,route,status,error_kind,attempts)
	 VALUES(?,?,'iso-to-xiso','failed','io_error',1)`, failedID, f.ids["iso"]); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.RetryFailed(t.Context(), failedID); err != nil {
		t.Fatal(err)
	}
	if job = f.waitJob(t, failedID); job.Status != "completed" || job.Completed != 1 {
		t.Fatalf("retried job: %+v", job)
	}
}

func TestConversionImportOriginalISO(t *testing.T) {
	f := setupConversion(t, nil, nil)
	importsDir := filepath.Join(f.downloads, "imports")
	if err := os.MkdirAll(importsDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(importsDir, "original.iso"),
		convTestPartition(convTestISOOptions{}), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(importsDir, "junk.iso"), []byte("nope"), 0644); err != nil {
		t.Fatal(err)
	}
	imports, available, err := f.engine.Imports(t.Context())
	if err != nil || !available || len(imports) != 2 {
		t.Fatalf("imports: %+v %v %v", imports, available, err)
	}
	var original *ConversionImport
	for n := range imports {
		if imports[n].Name == "original.iso" {
			original = &imports[n]
		}
	}
	if original == nil || original.DetectedFormat != "iso-original" ||
		original.TitleID != "4E4D080B" || !original.Matched {
		t.Fatalf("import probe wrong: %+v", original)
	}
	output, err := f.engine.Import(t.Context(), "original.iso")
	if err != nil {
		t.Fatal(err)
	}
	if output.Format != "iso-original" || output.Name != "originals/original.iso" ||
		output.SHA256 == "" || output.Route != "import" {
		t.Fatalf("imported output wrong: %+v", output)
	}
	if _, err := os.Stat(filepath.Join(importsDir, "original.iso")); err != nil {
		t.Fatal("import source should be left in place")
	}
	// Re-import never overwrites: unique suffix.
	again, err := f.engine.Import(t.Context(), "original.iso")
	if err != nil || again.Name != "originals/original-2.iso" {
		t.Fatalf("re-import: %+v %v", again, err)
	}
	if _, err := f.engine.Import(t.Context(), "../original.iso"); !errors.Is(err, ErrConversionInvalidImport) {
		t.Fatalf("traversal import: %v", err)
	}
	if _, err := f.engine.Import(t.Context(), "junk.iso"); !errors.Is(err, ErrConversionInvalidImport) {
		t.Fatalf("junk import: %v", err)
	}
}

func TestConversionSettingsAndSpace(t *testing.T) {
	f := setupConversion(t, nil, nil)
	settings, err := f.idx.ConversionSettings(t.Context())
	if err != nil || settings.Concurrency != 1 || !settings.AutoVerify {
		t.Fatalf("defaults: %+v %v", settings, err)
	}
	settings.Concurrency = 16 // clamped to max 4
	settings.CPULimit = 1.5
	saved, err := f.engine.SetConversionSettings(t.Context(), settings, "secret-token")
	if err != nil {
		t.Fatal(err)
	}
	if saved.Concurrency != 4 || !saved.HasToken || saved.EffectiveConcurrency() != 2 {
		t.Fatalf("saved settings: %+v effective %d", saved, saved.EffectiveConcurrency())
	}
	// Empty token keeps the saved one.
	saved, err = f.engine.SetConversionSettings(t.Context(), saved, "")
	if err != nil || !saved.HasToken {
		t.Fatalf("token preservation: %+v %v", saved, err)
	}
	// Path mappings must never point at the library or downloads.
	for _, local := range []string{"/library", "/library/games", "/downloads", "/etc", "relative"} {
		bad := saved
		bad.Compressatorium.PathMappings = []CompressatoriumPathMapping{{Local: local, Remote: "/shared"}}
		if _, err := f.engine.SetConversionSettings(t.Context(), bad, ""); !errors.Is(err, ErrConversionInvalidSettings) {
			t.Fatalf("mapping %q accepted: %v", local, err)
		}
	}
	good := saved
	good.Compressatorium.PathMappings = []CompressatoriumPathMapping{
		{Local: f.workspace, Remote: "/shared/workspace"},
		{Local: "/output", Remote: "/shared/output"},
	}
	if _, err := f.engine.SetConversionSettings(t.Context(), good, ""); err != nil {
		t.Fatalf("valid mappings rejected: %v", err)
	}
	// Insufficient space is refused before a job is created.
	full := setupConversion(t, nil, func(opts *ConversionEngineOptions) {
		opts.FreeBytes = func(string) (int64, bool) { return 0, true }
	})
	if _, err := full.engine.Start(t.Context(), []int64{full.ids["iso"]}, RouteISOToGOD, false); !errors.Is(err, ErrConversionInsufficientSpace) {
		t.Fatalf("full storage start: %v", err)
	}
	// Absent workspace degrades gracefully.
	absent := setupConversion(t, nil, func(opts *ConversionEngineOptions) {
		opts.WorkspaceDir = filepath.Join(t.TempDir(), "missing")
	})
	summary, err := absent.engine.Summary(t.Context())
	if err != nil || summary.WorkspaceAvailable {
		t.Fatalf("absent workspace summary: %+v %v", summary, err)
	}
	if _, err := absent.engine.Start(t.Context(), []int64{absent.ids["iso"]}, RouteISOToGOD, false); !errors.Is(err, ErrConversionWorkspaceUnavailable) {
		t.Fatalf("absent workspace start: %v", err)
	}
}

// fakeCompressatorium implements the engine's provider interface and
// writes a synthetic ZAR next to the staged input, like the real
// service writing into the shared volume.
type fakeCompressatorium struct {
	workspace  string
	remoteSeen string
	modeSeen   string
	cancelled  bool
}

func (f *fakeCompressatorium) Test(ctx context.Context) (CompressatoriumStatus, error) {
	return CompressatoriumStatus{
		Version: "4.6.0", Capabilities: []string{"iso-to-zar", "iso-to-xiso-external"},
		Details: []CompressatoriumCapability{
			{Route: "iso-to-zar", Tool: "rom_converto", Mode: "zar_compress", Available: true},
			{Route: "iso-to-xiso-external", Tool: "xiso", Mode: "xiso_rewrite", Available: true},
		},
	}, nil
}
func (f *fakeCompressatorium) Submit(ctx context.Context, remotePath, mode string) (string, error) {
	f.remoteSeen, f.modeSeen = remotePath, mode
	return "job-1", nil
}
func (f *fakeCompressatorium) Poll(ctx context.Context, jobID string) (CompressatoriumJobState, error) {
	local := filepath.Join(f.workspace, filepath.FromSlash(strings.TrimPrefix(f.remoteSeen, "/shared/workspace/")))
	if f.modeSeen == "xiso_rewrite" {
		// Produce a real trimmed XISO with the native core, like the
		// external service's rewrite would.
		dest := filepath.Join(filepath.Dir(local), "rewritten")
		if err := os.Mkdir(dest, 0755); err != nil {
			return CompressatoriumJobState{}, err
		}
		result, err := Convert(ctx, ConversionSource{
			Kind: "iso",
			Open: func() (*os.File, error) { return os.Open(local) },
		}, RouteISOToXISO, dest, nil)
		if err != nil {
			return CompressatoriumJobState{}, err
		}
		data, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(result.OutputPath)))
		if err != nil {
			return CompressatoriumJobState{}, err
		}
		rewritten := strings.TrimSuffix(local, ".xiso.iso") + ".rewritten.iso"
		if err := os.WriteFile(rewritten, data, 0644); err != nil {
			return CompressatoriumJobState{}, err
		}
		remote := "/shared/workspace/" + filepath.ToSlash(strings.TrimPrefix(rewritten, f.workspace+"/"))
		return CompressatoriumJobState{Status: "completed", Progress: 100, OutputPath: remote}, nil
	}
	zar := strings.TrimSuffix(local, ".xiso.iso") + ".zar"
	if err := os.WriteFile(zar, []byte("synthetic zar payload"), 0644); err != nil {
		return CompressatoriumJobState{}, err
	}
	remote := "/shared/workspace/" + filepath.ToSlash(strings.TrimPrefix(zar, f.workspace+"/"))
	return CompressatoriumJobState{Status: "completed", Progress: 100, OutputPath: remote}, nil
}
func (f *fakeCompressatorium) Cancel(ctx context.Context, jobID string) error {
	f.cancelled = true
	return nil
}

func TestConversionCompressatoriumZAR(t *testing.T) {
	fake := &fakeCompressatorium{}
	f := setupConversion(t, func(ctx context.Context) (CompressatoriumClient, error) {
		return fake, nil
	}, nil)
	fake.workspace = f.workspace

	settings, err := f.idx.ConversionSettings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	settings.Compressatorium.Enabled = true
	settings.Compressatorium.BaseURL = "http://compressatorium.local:8080"
	settings.Compressatorium.PathMappings = []CompressatoriumPathMapping{
		{Local: f.workspace, Remote: "/shared/workspace"},
	}
	if _, err := f.engine.SetConversionSettings(t.Context(), settings, "tok"); err != nil {
		t.Fatal(err)
	}
	// Saving settings refreshes persisted capabilities, so ZAR is
	// available immediately after the save (fake reports capability).
	if _, err := f.engine.Plan(t.Context(), []int64{f.ids["iso"]}, RouteISOToZAR); err != nil {
		t.Fatalf("zar after settings-save refresh: %v", err)
	}
	result, err := f.engine.TestCompressatorium(t.Context())
	if err != nil || !result.OK || result.Version != "4.6.0" || len(result.Capabilities) != 2 {
		t.Fatalf("test result: %+v %v", result, err)
	}
	summary, err := f.engine.Summary(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	zarAvailable := false
	for _, route := range summary.Routes {
		if route.Route == RouteISOToZAR {
			zarAvailable = route.Available
		}
	}
	if !zarAvailable || !summary.Settings.LastTestOK {
		t.Fatalf("summary after test: %+v", summary.Settings)
	}
	job, err := f.engine.Start(t.Context(), []int64{f.ids["iso"]}, RouteISOToZAR, true)
	if err != nil {
		t.Fatal(err)
	}
	if job = f.waitJob(t, job.ID); job.Status != "completed" {
		items, _ := f.engine.JobItems(t.Context(), job.ID)
		t.Fatalf("zar job: %+v items %+v", job, items)
	}
	if fake.modeSeen != "zar_compress" || !strings.HasPrefix(fake.remoteSeen, "/shared/workspace/conversion/") {
		t.Fatalf("submit saw mode=%q path=%q", fake.modeSeen, fake.remoteSeen)
	}
	if strings.Contains(fake.remoteSeen, f.root) {
		t.Fatal("library path leaked to compressatorium")
	}
	outputs, _ := f.engine.Outputs(t.Context(), 10)
	if len(outputs) != 1 || outputs[0].Format != "zar" ||
		outputs[0].Name != "4E4D080B-0ABC1234.zar" || outputs[0].SHA256 == "" {
		t.Fatalf("zar output wrong: %+v", outputs)
	}
}

// blockingCompressatorium blocks in Poll until its context is
// cancelled (pause), then completes on the next attempt.
type blockingCompressatorium struct {
	fakeCompressatorium
	mu      sync.Mutex
	polls   int
	started chan struct{}
	once    sync.Once
}

func (b *blockingCompressatorium) Poll(ctx context.Context, jobID string) (CompressatoriumJobState, error) {
	b.mu.Lock()
	b.polls++
	poll := b.polls
	b.mu.Unlock()
	if poll == 1 {
		b.once.Do(func() { close(b.started) })
		<-ctx.Done()
		return CompressatoriumJobState{}, ctx.Err()
	}
	return b.fakeCompressatorium.Poll(ctx, jobID)
}

func TestConversionPauseCancelsInFlightAndResume(t *testing.T) {
	blocking := &blockingCompressatorium{started: make(chan struct{})}
	f := setupConversion(t, func(ctx context.Context) (CompressatoriumClient, error) {
		return blocking, nil
	}, nil)
	blocking.workspace = f.workspace
	settings, err := f.idx.ConversionSettings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	settings.Compressatorium.Enabled = true
	settings.Compressatorium.BaseURL = "http://compressatorium.local:8080"
	settings.Compressatorium.PathMappings = []CompressatoriumPathMapping{
		{Local: f.workspace, Remote: "/shared/workspace"},
	}
	if _, err := f.engine.SetConversionSettings(t.Context(), settings, "tok"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.TestCompressatorium(t.Context()); err != nil {
		t.Fatal(err)
	}
	job, err := f.engine.Start(t.Context(), []int64{f.ids["iso"]}, RouteISOToZAR, false)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-blocking.started:
	case <-time.After(10 * time.Second):
		t.Fatal("external job never started")
	}
	job, err = f.engine.Pause(t.Context(), job.ID)
	if err != nil || job.Status != "paused" || job.Queued != 1 || job.Running != 0 {
		t.Fatalf("paused job: %+v %v", job, err)
	}
	if _, err := f.engine.Resume(t.Context(), job.ID); err != nil {
		t.Fatal(err)
	}
	if job = f.waitJob(t, job.ID); job.Status != "completed" || job.Completed != 1 {
		items, _ := f.engine.JobItems(t.Context(), job.ID)
		t.Fatalf("resumed job: %+v items %+v", job, items)
	}
}
