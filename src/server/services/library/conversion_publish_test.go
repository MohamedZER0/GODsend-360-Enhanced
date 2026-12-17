package library

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Regression tests for destination-side staging publication, fail-
// closed collisions and shared-pool space accounting. Synthetic
// trees only.

func publishFixtureEngine(t *testing.T) (*ConversionEngine, string, string) {
	t.Helper()
	workspace, output := t.TempDir(), t.TempDir()
	return &ConversionEngine{opts: ConversionEngineOptions{
		WorkspaceDir: workspace, OutputDir: output,
	}}, workspace, output
}

func writeTree(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s absent, err=%v", path, err)
	}
}

func assertNoStaging(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), publishStagingPrefix) {
			t.Fatalf("staging leftover %s in %s", entry.Name(), dir)
		}
	}
}

func TestPublishInterruptedLeavesNoCompletedOutput(t *testing.T) {
	engine, workspace, output := publishFixtureEngine(t)
	work := filepath.Join(workspace, "item")
	writeTree(t, work, "GAME-1/default.xex", "exe")
	writeTree(t, work, "GAME-1/data/a.bin", "a")
	writeTree(t, work, "GAME-1/data/b.bin", "b")
	// Crash after staging, before the commit rename.
	engine.publishFault = func(stage string) error {
		if stage == "staged" {
			return errors.New("simulated crash")
		}
		return nil
	}
	result := ConversionResult{Format: FormatXEXExtracted, OutputPath: "GAME-1"}
	if _, err := engine.publishOutput(work, result); err == nil {
		t.Fatal("interrupted publish succeeded")
	}
	assertAbsent(t, filepath.Join(output, "GAME-1"))
	assertNoStaging(t, output)
	// A retry reconverts into the workspace, then publishes cleanly.
	writeTree(t, work, "GAME-1/default.xex", "exe")
	writeTree(t, work, "GAME-1/data/b.bin", "b")
	engine.publishFault = nil
	name, err := engine.publishOutput(work, result)
	if err != nil || name != "GAME-1" {
		t.Fatalf("retry publish: %q %v", name, err)
	}
	if data, err := os.ReadFile(filepath.Join(output, "GAME-1", "data", "b.bin")); err != nil || string(data) != "b" {
		t.Fatalf("published tree incomplete: %q %v", data, err)
	}
}

func TestPublishGODInterruptedRollsBackData(t *testing.T) {
	engine, workspace, output := publishFixtureEngine(t)
	work := filepath.Join(workspace, "item")
	writeTree(t, work, "4E4D080B/00007000/0ABC1234", "header")
	writeTree(t, work, "4E4D080B/00007000/0ABC1234.data/Data0000", "segment")
	// Crash after the .data rename, before the header commit.
	engine.publishFault = func(stage string) error {
		if stage == "god-data-renamed" {
			return errors.New("simulated crash")
		}
		return nil
	}
	result := ConversionResult{Format: FormatGOD, OutputPath: "4E4D080B/00007000/0ABC1234"}
	if _, err := engine.publishOutput(work, result); err == nil {
		t.Fatal("interrupted GOD publish succeeded")
	}
	destDir := filepath.Join(output, "4E4D080B", "00007000")
	assertAbsent(t, filepath.Join(destDir, "0ABC1234"))
	assertAbsent(t, filepath.Join(destDir, "0ABC1234.data"))
	assertNoStaging(t, destDir)
}

func TestPublishRecoveryCleansOrphansButNotUserFiles(t *testing.T) {
	engine, _, output := publishFixtureEngine(t)
	// Orphaned staging dir and GOD marker + .data without header,
	// as a hard crash would leave them.
	writeTree(t, output, publishStagingPrefix+"123/GAME-9/default.xex", "partial")
	destDir := filepath.Join(output, "4E4D080B", "00007000")
	writeTree(t, destDir, "0ABC1234.data/Data0000", "orphan segment")
	writeTree(t, destDir, publishStagingPrefix+"0ABC1234.marker", "")
	writeTree(t, destDir, publishStagingPrefix+"xyz/GAME-9/default.xex", "partial")
	// A completed GOD pair with a leftover marker, and a user's own
	// .data directory without our marker: both must survive.
	writeTree(t, destDir, "11111111", "header")
	writeTree(t, destDir, "11111111.data/Data0000", "segment")
	writeTree(t, destDir, publishStagingPrefix+"11111111.marker", "")
	writeTree(t, destDir, "22222222.data/Data0000", "user segment")

	engine.removeStalePublish()

	assertAbsent(t, filepath.Join(output, publishStagingPrefix+"123"))
	assertAbsent(t, filepath.Join(destDir, "0ABC1234.data"))
	assertAbsent(t, filepath.Join(destDir, "0ABC1234"))
	assertNoStaging(t, output)
	assertNoStaging(t, destDir)
	for _, keep := range []string{"11111111", "11111111.data/Data0000", "22222222.data/Data0000"} {
		if _, err := os.Lstat(filepath.Join(destDir, filepath.FromSlash(keep))); err != nil {
			t.Fatalf("recovery removed %s: %v", keep, err)
		}
	}
}

func TestPublishCollisionFailsClosed(t *testing.T) {
	engine, workspace, output := publishFixtureEngine(t)
	// Existing extracted directory with its own file: publication
	// must not merge into it or suffix around it.
	writeTree(t, output, "GAME-1/existing.bin", "keep me")
	work := filepath.Join(workspace, "item")
	writeTree(t, work, "GAME-1/default.xex", "exe")
	result := ConversionResult{Format: FormatXEXExtracted, OutputPath: "GAME-1"}
	if _, err := engine.publishOutput(work, result); !errors.Is(err, ErrConversionOutputConflict) {
		t.Fatalf("dir collision: %v", err)
	}
	if data, _ := os.ReadFile(filepath.Join(output, "GAME-1", "existing.bin")); string(data) != "keep me" {
		t.Fatalf("existing output modified: %q", data)
	}
	assertAbsent(t, filepath.Join(output, "GAME-1", "default.xex"))
	assertAbsent(t, filepath.Join(output, "GAME-1-2"))

	// Existing file where a file output would land.
	writeTree(t, output, "GAME-2.iso", "keep me too")
	work2 := filepath.Join(workspace, "item2")
	writeTree(t, work2, "GAME-2.iso", "new image")
	if _, err := engine.publishOutput(work2, ConversionResult{
		Format: FormatISOReconstructed, OutputPath: "GAME-2.iso",
	}); !errors.Is(err, ErrConversionOutputConflict) {
		t.Fatalf("file collision: %v", err)
	}
	if data, _ := os.ReadFile(filepath.Join(output, "GAME-2.iso")); string(data) != "keep me too" {
		t.Fatalf("existing file overwritten: %q", data)
	}

	// Existing GOD .data without header blocks the pair.
	writeTree(t, output, "4E4D080B/00007000/0ABC1234.data/Data0000", "user segment")
	work3 := filepath.Join(workspace, "item3")
	writeTree(t, work3, "4E4D080B/00007000/0ABC1234", "header")
	writeTree(t, work3, "4E4D080B/00007000/0ABC1234.data/Data0000", "segment")
	if _, err := engine.publishOutput(work3, ConversionResult{
		Format: FormatGOD, OutputPath: "4E4D080B/00007000/0ABC1234",
	}); !errors.Is(err, ErrConversionOutputConflict) {
		t.Fatalf("GOD collision: %v", err)
	}
	assertAbsent(t, filepath.Join(output, "4E4D080B", "00007000", "0ABC1234"))
	if data, _ := os.ReadFile(filepath.Join(output, "4E4D080B", "00007000", "0ABC1234.data", "Data0000")); string(data) != "user segment" {
		t.Fatalf("existing .data merged into: %q", data)
	}
}

func TestPublishConcurrentSameNameOneWins(t *testing.T) {
	engine, workspace, output := publishFixtureEngine(t)
	result := ConversionResult{Format: FormatXEXExtracted, OutputPath: "GAME-1"}
	works := make([]string, 4)
	for n := range works {
		works[n] = filepath.Join(workspace, "item", string(rune('a'+n)))
		writeTree(t, works[n], "GAME-1/default.xex", "exe")
		writeTree(t, works[n], "GAME-1/only-"+string(rune('a'+n))+".bin", "x")
	}
	var wg sync.WaitGroup
	errs := make([]error, len(works))
	for n := range works {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_, errs[n] = engine.publishOutput(works[n], result)
		}(n)
	}
	wg.Wait()
	succeeded, conflicts := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, ErrConversionOutputConflict):
			conflicts++
		default:
			t.Fatalf("unexpected publish error: %v", err)
		}
	}
	if succeeded != 1 || conflicts != len(works)-1 {
		t.Fatalf("succeeded=%d conflicts=%d", succeeded, conflicts)
	}
	// Exactly one publisher's tree landed; no merged files.
	entries, err := os.ReadDir(filepath.Join(output, "GAME-1"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("merged output tree: %v", entries)
	}
	assertNoStaging(t, output)
}

func TestSharedPoolSpaceAccounting(t *testing.T) {
	const need = 100 << 20
	// Free space fits either side alone but not both together.
	free := int64(need + conversionSpaceMargin + (10 << 20))
	shared := &ConversionEngine{opts: ConversionEngineOptions{
		WorkspaceDir: t.TempDir(), OutputDir: t.TempDir(),
		FreeBytes: func(string) (int64, bool) { return free, true },
		DeviceID:  func(string) (string, bool) { return "pool-1", true },
	}}
	if err := shared.checkConversionSpace(need, need); !errors.Is(err, ErrConversionInsufficientSpace) {
		t.Fatalf("shared pool combined check: %v", err)
	}
	// Same numbers on separate pools are fine.
	separate := &ConversionEngine{opts: ConversionEngineOptions{
		WorkspaceDir: t.TempDir(), OutputDir: t.TempDir(),
		FreeBytes: func(string) (int64, bool) { return free, true },
		DeviceID: func(dir string) (string, bool) {
			return dir, true // distinct identity per root
		},
	}}
	if err := separate.checkConversionSpace(need, need); err != nil {
		t.Fatalf("separate pools check: %v", err)
	}
	// Unknown identity assumes a shared pool (conservative).
	unknown := &ConversionEngine{opts: ConversionEngineOptions{
		WorkspaceDir: t.TempDir(), OutputDir: t.TempDir(),
		FreeBytes: func(string) (int64, bool) { return free, true },
		DeviceID:  func(string) (string, bool) { return "", false },
	}}
	if err := unknown.checkConversionSpace(need, need); !errors.Is(err, ErrConversionInsufficientSpace) {
		t.Fatalf("unknown pool check: %v", err)
	}
	// Intermediate images count toward the workspace peak.
	if workspace, output := conversionPeak(RouteXEXToGOD, need, need); workspace != 2*need || output != need {
		t.Fatalf("xex-to-god peak: %d %d", workspace, output)
	}
	if workspace, _ := conversionPeak(RouteISOToZAR, need/2, need); workspace != need+need/2 {
		t.Fatalf("zar peak: %d", workspace)
	}
}

func TestStartRefusesSharedPoolExhaustion(t *testing.T) {
	// Plan estimate for the synthetic ISO is small; give the pool
	// room for one side only. Start must refuse before creating a
	// job when workspace and output share the pool.
	probe := setupConversion(t, nil, nil)
	plan, err := probe.engine.Plan(t.Context(), []int64{probe.ids["iso"]}, RouteISOToGOD)
	if err != nil {
		t.Fatal(err)
	}
	estimated := plan.TotalEstimatedBytes
	free := estimated + conversionSpaceMargin
	shared := setupConversion(t, nil, func(opts *ConversionEngineOptions) {
		opts.FreeBytes = func(string) (int64, bool) { return free, true }
		opts.DeviceID = func(string) (string, bool) { return "pool-1", true }
	})
	if _, err := shared.engine.Start(t.Context(), []int64{shared.ids["iso"]}, RouteISOToGOD, false); !errors.Is(err, ErrConversionInsufficientSpace) {
		t.Fatalf("shared-pool start: %v", err)
	}
	separate := setupConversion(t, nil, func(opts *ConversionEngineOptions) {
		opts.FreeBytes = func(string) (int64, bool) { return free, true }
		opts.DeviceID = func(dir string) (string, bool) { return dir, true }
	})
	job, err := separate.engine.Start(t.Context(), []int64{separate.ids["iso"]}, RouteISOToGOD, false)
	if err != nil {
		t.Fatalf("separate-pool start: %v", err)
	}
	if done := separate.waitJob(t, job.ID); done.Status != "completed" {
		t.Fatalf("separate-pool job: %+v", done)
	}
}

func TestPublishIntentReconciledAfterCrash(t *testing.T) {
	f := setupConversion(t, nil, nil)
	job, err := f.engine.Start(t.Context(), []int64{f.ids["iso"]}, RouteISOToGOD, false)
	if err != nil {
		t.Fatal(err)
	}
	if done := f.waitJob(t, job.ID); done.Status != "completed" {
		t.Fatalf("job: %+v", done)
	}
	// Simulate a crash after the commit rename but before the
	// inventory insert and item completion were recorded.
	if _, err := f.idx.db.ExecContext(t.Context(),
		"DELETE FROM conversion_outputs"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.idx.db.ExecContext(t.Context(),
		"UPDATE conversion_jobs SET status='running' WHERE id=?", job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.idx.db.ExecContext(t.Context(),
		"UPDATE conversion_job_items SET status='running' WHERE job_id=?", job.ID); err != nil {
		t.Fatal(err)
	}
	f.engine.Close()
	restarted, err := NewConversionEngine(f.idx, nil, ConversionEngineOptions{
		WorkspaceDir: f.workspace, OutputDir: f.output, DownloadsDir: f.downloads,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	outputs, err := restarted.Outputs(t.Context(), 10)
	if err != nil || len(outputs) != 1 {
		t.Fatalf("reconciled inventory: %+v %v", outputs, err)
	}
	items, err := restarted.JobItems(t.Context(), job.ID)
	if err != nil || len(items) != 1 || items[0].Status != "completed" {
		t.Fatalf("reconciled item: %+v %v", items, err)
	}
	// An intent whose output never landed is cleared, not completed.
	if _, err := f.idx.db.ExecContext(t.Context(),
		"UPDATE conversion_job_items SET status='pending',output_name='MISSING-1' WHERE job_id=?", job.ID); err != nil {
		t.Fatal(err)
	}
	restarted.reconcilePublished(t.Context())
	items, err = restarted.JobItems(t.Context(), job.ID)
	if err != nil || items[0].OutputName != "" || items[0].Status != "pending" {
		t.Fatalf("missing-output intent: %+v %v", items, err)
	}
}
