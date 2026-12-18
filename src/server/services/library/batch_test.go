package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// insertPkg writes one synthetic visible package row directly, bypassing
// the scanner; batch/collection logic reads the same catalog either way.
func insertPkg(t *testing.T, idx *Index, id int64, kind, titleID, name string) {
	t.Helper()
	item := Item{
		ID: id, Path: fmt.Sprintf("synthetic/%d", id), Kind: kind, TitleID: titleID,
		Name: name, Format: "STFS", Validation: "metadata-validated",
		Disc: 1, Discs: 1, Size: 100,
	}
	body, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := idx.db.Exec(`INSERT INTO packages
	 (id,path,kind,title_id,format,validation,name,size,duplicate,missing,body)
	 VALUES(?,?,?,?,?,?,?,?,0,0,?)`,
		id, item.Path, kind, titleID, item.Format, item.Validation, name, item.Size, string(body)); err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func waitJob(t *testing.T, idx *Index, id int64, statuses ...string) BatchJob {
	t.Helper()
	var job BatchJob
	waitFor(t, fmt.Sprintf("job %d in %v", id, statuses), func() bool {
		var err error
		job, err = idx.BatchJob(t.Context(), id)
		if err != nil {
			return false
		}
		for _, s := range statuses {
			if job.Status == s {
				return true
			}
		}
		return false
	})
	return job
}

type mockProvider struct {
	name string
	art  []byte
	fn   func(ctx context.Context, titleID string) (BatchLookup, error)

	mu      sync.Mutex
	lookups map[string]int
}

func (m *mockProvider) Name() string { return m.name }

func (m *mockProvider) Lookup(ctx context.Context, titleID, name string) (BatchLookup, error) {
	m.mu.Lock()
	if m.lookups == nil {
		m.lookups = map[string]int{}
	}
	m.lookups[titleID]++
	m.mu.Unlock()
	if m.fn != nil {
		return m.fn(ctx, titleID)
	}
	return BatchLookup{
		CanonicalTitle: "Canonical " + titleID, Publisher: "Example Publisher",
		ProviderRef: titleID,
		Artwork:     []BatchArtworkCandidate{{Kind: "cover", URL: "mock://cover", ProviderRef: titleID}},
	}, nil
}

func (m *mockProvider) FetchArtwork(ctx context.Context, c BatchArtworkCandidate) ([]byte, error) {
	return m.art, nil
}

func (m *mockProvider) lookupCount(titleID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lookups[titleID]
}

func batchFixture(t *testing.T, providers ...BatchProvider) (*Index, *BatchEngine) {
	t.Helper()
	idx := openFixture(t, t.TempDir(), t.TempDir())
	settings := DefaultBatchSettings()
	settings.MinRequestIntervalMS = 0
	if err := idx.SetBatchSettings(t.Context(), settings); err != nil {
		t.Fatal(err)
	}
	engine, err := NewBatchEngine(idx, func(ctx context.Context) ([]BatchProvider, error) {
		return providers, nil
	}, BatchEngineOptions{MaxAttempts: 3, BackoffBase: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)
	return idx, engine
}

func TestCollectionFiltering(t *testing.T) {
	idx := openFixture(t, t.TempDir(), t.TempDir())
	insertPkg(t, idx, 1, "god", "11111111", "Alpha Game (USA) (Disc 1)")
	insertPkg(t, idx, 2, "god", "11111111", "Alpha Game (USA) (Disc 2)")
	insertPkg(t, idx, 3, "xbla", "22222222", "Beta Arcade")
	insertPkg(t, idx, 4, "iso", "33333333", "Gamma Disc")
	insertPkg(t, idx, 5, "xex", "44444444", "Delta Folder")
	insertPkg(t, idx, 6, "dlc", "22222222", "Beta DLC")
	// Same title/edition in two collections: each collection sees its own.
	insertPkg(t, idx, 7, "god", "55555555", "Epsilon Game")
	insertPkg(t, idx, 8, "xbla", "55555555", "Epsilon Game")

	ctx := t.Context()
	for collection, want := range map[string][]string{
		"all":  {"11111111", "22222222", "33333333", "44444444", "55555555"},
		"":     {"11111111", "22222222", "33333333", "44444444", "55555555"},
		"GOD":  {"11111111", "55555555"},
		"god":  {"11111111", "55555555"},
		"ISO":  {"33333333"},
		"XEX":  {"44444444"},
		"XBLA": {"22222222", "55555555"},
	} {
		page, err := idx.BrowseGroups(ctx, GroupFilter{Collection: collection, Limit: 500})
		if err != nil {
			t.Fatalf("collection %q: %v", collection, err)
		}
		if page.Total != len(want) {
			t.Fatalf("collection %q total = %d, want %d (%+v)", collection, page.Total, len(want), page.Groups)
		}
		got := map[string]bool{}
		for _, g := range page.Groups {
			got[g.TitleID] = true
			normalized, _ := NormalizeCollection(collection)
			for _, d := range g.Discs {
				if normalized != "all" && d.Kind != normalized {
					t.Errorf("collection %q group %s contains %s disc", collection, g.TitleID, d.Kind)
				}
			}
		}
		for _, id := range want {
			if !got[id] {
				t.Errorf("collection %q missing title %s", collection, id)
			}
		}
	}
	// The reported bug: XBLA must not appear in the GOD collection.
	page, err := idx.BrowseGroups(ctx, GroupFilter{Collection: "god", Search: "beta"})
	if err != nil || page.Total != 0 {
		t.Fatalf("XBLA leaked into GOD search: %+v %v", page, err)
	}
	// Search and pagination respect the collection.
	page, err = idx.BrowseGroups(ctx, GroupFilter{Collection: "xbla", Search: "epsilon"})
	if err != nil || page.Total != 1 || page.Groups[0].DLCCount != 0 {
		t.Fatalf("xbla search: %+v %v", page, err)
	}
	page, err = idx.BrowseGroups(ctx, GroupFilter{Collection: "all", Limit: 2, Offset: 4})
	if err != nil || page.Total != 5 || len(page.Groups) != 1 {
		t.Fatalf("pagination: %+v %v", page, err)
	}
	if _, err := idx.BrowseGroups(ctx, GroupFilter{Collection: "dlc"}); err == nil {
		t.Fatal("dlc collection accepted in Games mode")
	}
	// Packages mode is unchanged.
	packages, err := idx.Browse(ctx, Filter{Kind: "god", Limit: 500})
	if err != nil || packages.Total != 3 {
		t.Fatalf("packages god: %+v %v", packages, err)
	}
	packages, err = idx.Browse(ctx, Filter{Kind: "games", Limit: 500})
	if err != nil || packages.Total != 7 {
		t.Fatalf("packages games: %+v %v", packages, err)
	}
}

func TestBatchLifecycleAndPartial(t *testing.T) {
	provider := &mockProvider{name: "mock", art: testPNG(t, 64, 64, false)}
	provider.fn = func(ctx context.Context, titleID string) (BatchLookup, error) {
		switch titleID {
		case "22222222": // metadata but no artwork: partial, not success
			return BatchLookup{CanonicalTitle: "Beta Canonical"}, nil
		case "33333333":
			return BatchLookup{}, &BatchError{Kind: "not_found"}
		}
		return BatchLookup{
			CanonicalTitle: "Alpha Canonical",
			Artwork:        []BatchArtworkCandidate{{Kind: "cover", URL: "mock://c"}},
		}, nil
	}
	idx, engine := batchFixture(t, provider)
	insertPkg(t, idx, 1, "god", "11111111", "Alpha Game (Disc 1)")
	insertPkg(t, idx, 2, "god", "11111111", "Alpha Game (Disc 2)")
	insertPkg(t, idx, 3, "xbla", "22222222", "Beta Arcade")
	insertPkg(t, idx, 4, "iso", "33333333", "Gamma Disc")
	insertPkg(t, idx, 5, "dlc", "44444444", "Orphan DLC")

	job, err := engine.Start(t.Context(), BatchRequest{Mode: BatchModeAll})
	if err != nil {
		t.Fatal(err)
	}
	if job.Total != 3 { // unique titles, multi-disc once, related-only excluded
		t.Fatalf("total = %d, want 3", job.Total)
	}
	job = waitJob(t, idx, job.ID, "completed")
	if job.Success != 1 || job.Partial != 1 || job.Failed != 1 || job.Done != 3 || job.Remaining != 0 {
		t.Fatalf("progress: %+v", job)
	}
	items, total, err := idx.BatchItems(t.Context(), job.ID, "failed", 100, 0)
	if err != nil || total != 1 || items[0].TitleID != "33333333" || items[0].ErrorKind != "not_found" {
		t.Fatalf("failed items: %+v %d %v", items, total, err)
	}
	items, _, _ = idx.BatchItems(t.Context(), job.ID, "partial", 100, 0)
	if len(items) != 1 || !items[0].MetadataOK || items[0].ArtworkOK || items[0].ErrorKind != "no_artwork" {
		t.Fatalf("partial item: %+v", items)
	}
	meta, _, _ := idx.TitleMetadata(t.Context(), "11111111")
	if meta.CanonicalTitle != "Alpha Canonical" || meta.Provider != "mock" {
		t.Fatalf("metadata not stored: %+v", meta)
	}
	arts, _ := idx.ListArtwork(t.Context(), "11111111")
	if len(arts) != 1 || !arts[0].Selected || arts[0].Kind != "cover" {
		t.Fatalf("artwork not stored/selected: %+v", arts)
	}
	if provider.lookupCount("11111111") != 1 {
		t.Fatalf("multi-disc title looked up %d times", provider.lookupCount("11111111"))
	}

	// Second run without force: satisfied title is skipped without traffic.
	job2, err := engine.Start(t.Context(), BatchRequest{Mode: BatchModeAll})
	if err != nil {
		t.Fatal(err)
	}
	job2 = waitJob(t, idx, job2.ID, "completed")
	if job2.Skipped != 1 || provider.lookupCount("11111111") != 1 {
		t.Fatalf("second run: %+v lookups=%d", job2, provider.lookupCount("11111111"))
	}
}

func TestBatchMissingCoversAndManualProtection(t *testing.T) {
	provider := &mockProvider{name: "mock", art: testPNG(t, 80, 80, false)}
	idx, engine := batchFixture(t, provider)
	insertPkg(t, idx, 1, "god", "11111111", "Alpha Game")
	insertPkg(t, idx, 2, "xbla", "22222222", "Beta Arcade")
	manual, err := idx.StoreArtwork(t.Context(), "11111111", "cover", "local", "", testPNG(t, 64, 64, false))
	if err != nil || !manual.Selected {
		t.Fatalf("manual import: %+v %v", manual, err)
	}

	job, err := engine.Start(t.Context(), BatchRequest{Mode: BatchModeMissingCovers})
	if err != nil {
		t.Fatal(err)
	}
	if job.Total != 1 { // manual cover counts as present
		t.Fatalf("missing-covers total = %d, want 1", job.Total)
	}
	waitJob(t, idx, job.ID, "completed")
	if provider.lookupCount("11111111") != 0 {
		t.Fatal("title with manual cover was refetched")
	}

	// Force refresh of the manual-cover title stores an alternative but
	// never changes the manual selection.
	job, err = engine.Start(t.Context(), BatchRequest{
		Mode: BatchModeSelected, TitleIDs: []string{"11111111"},
	})
	if err != nil {
		t.Fatal(err)
	}
	job = waitJob(t, idx, job.ID, "completed")
	if job.Success != 1 || !job.Force {
		t.Fatalf("force job: %+v", job)
	}
	arts, _ := idx.ListArtwork(t.Context(), "11111111")
	selected := 0
	for _, a := range arts {
		if a.Selected {
			selected++
			if a.ID != manual.ID || a.Provider != "local" {
				t.Fatalf("manual selection overwritten: %+v", a)
			}
		}
	}
	if selected != 1 || len(arts) != 2 {
		t.Fatalf("artwork after force: %+v", arts)
	}
	// Identical bytes from a provider must not steal manual provenance.
	if _, err := idx.StoreArtwork(t.Context(), "11111111", "cover", "mock", "x", testPNG(t, 64, 64, false)); err != nil {
		t.Fatal(err)
	}
	arts, _ = idx.ListArtwork(t.Context(), "11111111")
	for _, a := range arts {
		if a.ID == manual.ID && a.Provider != "local" {
			t.Fatalf("manual provenance lost: %+v", a)
		}
	}
}

func TestBatchPauseResumeCancel(t *testing.T) {
	gate := make(chan struct{})
	provider := &mockProvider{name: "mock", art: testPNG(t, 64, 64, false)}
	provider.fn = func(ctx context.Context, titleID string) (BatchLookup, error) {
		select {
		case <-gate:
		case <-ctx.Done():
			return BatchLookup{}, ctx.Err()
		}
		return BatchLookup{CanonicalTitle: "Canonical " + titleID,
			Artwork: []BatchArtworkCandidate{{Kind: "cover", URL: "mock://c"}}}, nil
	}
	idx, engine := batchFixture(t, provider)
	settings, _ := idx.BatchSettings(t.Context())
	settings.Concurrency = 1
	if err := idx.SetBatchSettings(t.Context(), settings); err != nil {
		t.Fatal(err)
	}
	insertPkg(t, idx, 1, "god", "11111111", "Alpha Game")
	insertPkg(t, idx, 2, "god", "22222222", "Beta Game")

	job, err := engine.Start(t.Context(), BatchRequest{Mode: BatchModeAll})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "first title running", func() bool {
		j, err := idx.BatchJob(t.Context(), job.ID)
		return err == nil && j.Running == 1
	})
	// A second job cannot start while one is active.
	if _, err := engine.Start(t.Context(), BatchRequest{Mode: BatchModeAll}); !errors.Is(err, ErrBatchBusy) {
		t.Fatalf("second start err = %v, want busy", err)
	}
	if _, err := engine.Pause(t.Context(), job.ID); err != nil {
		t.Fatal(err)
	}
	close(gate) // in-flight title finishes; the next must not be claimed
	waitFor(t, "one done while paused", func() bool {
		j, err := idx.BatchJob(t.Context(), job.ID)
		return err == nil && j.Status == "paused" && j.Done == 1 && j.Remaining == 1
	})
	time.Sleep(100 * time.Millisecond)
	if j, _ := idx.BatchJob(t.Context(), job.ID); j.Done != 1 {
		t.Fatalf("paused job kept processing: %+v", j)
	}
	if _, err := engine.Resume(t.Context(), job.ID); err != nil {
		t.Fatal(err)
	}
	job = waitJob(t, idx, job.ID, "completed")
	if job.Success != 2 {
		t.Fatalf("after resume: %+v", job)
	}
	if _, err := engine.Pause(t.Context(), job.ID); !errors.Is(err, ErrBatchTransition) {
		t.Fatalf("pause completed err = %v", err)
	}

	// Cancel: in-flight lookup aborts, remaining titles are skipped.
	provider.fn = func(ctx context.Context, titleID string) (BatchLookup, error) {
		<-ctx.Done()
		return BatchLookup{}, ctx.Err()
	}
	job, err = engine.Start(t.Context(), BatchRequest{Mode: BatchModeSelected, TitleIDs: []string{"11111111", "22222222"}})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "cancel target running", func() bool {
		j, err := idx.BatchJob(t.Context(), job.ID)
		return err == nil && j.Running == 1
	})
	if _, err := engine.Cancel(t.Context(), job.ID); err != nil {
		t.Fatal(err)
	}
	job = waitJob(t, idx, job.ID, "cancelled")
	waitFor(t, "cancelled items skipped", func() bool {
		j, err := idx.BatchJob(t.Context(), job.ID)
		return err == nil && j.Skipped == 2 && j.Failed == 0 && j.Remaining == 0
	})
}

func TestBatchRetryFailedAndBackoff(t *testing.T) {
	var mu sync.Mutex
	fail := true
	provider := &mockProvider{name: "mock", art: testPNG(t, 64, 64, false)}
	provider.fn = func(ctx context.Context, titleID string) (BatchLookup, error) {
		mu.Lock()
		defer mu.Unlock()
		if fail {
			return BatchLookup{}, &BatchError{Kind: "provider_unavailable"}
		}
		return BatchLookup{CanonicalTitle: "Recovered",
			Artwork: []BatchArtworkCandidate{{Kind: "cover", URL: "mock://c"}}}, nil
	}
	idx, engine := batchFixture(t, provider)
	insertPkg(t, idx, 1, "god", "11111111", "Alpha Game")

	job, err := engine.Start(t.Context(), BatchRequest{Mode: BatchModeAll})
	if err != nil {
		t.Fatal(err)
	}
	job = waitJob(t, idx, job.ID, "completed")
	if job.Failed != 1 {
		t.Fatalf("first run: %+v", job)
	}
	items, _, _ := idx.BatchItems(t.Context(), job.ID, "", 10, 0)
	if items[0].Attempts != 3 || items[0].ErrorKind != "provider_unavailable" {
		t.Fatalf("retry attempts not recorded: %+v", items[0])
	}
	mu.Lock()
	fail = false
	mu.Unlock()
	if _, err := engine.RetryFailed(t.Context(), job.ID); err != nil {
		t.Fatal(err)
	}
	job = waitJob(t, idx, job.ID, "completed")
	if job.Success != 1 || job.Failed != 0 {
		t.Fatalf("after retry-failed: %+v", job)
	}
	if _, err := engine.RetryFailed(t.Context(), job.ID); !errors.Is(err, ErrBatchTransition) {
		t.Fatalf("retry with no failures err = %v", err)
	}
}

func TestBatchRestartReconciliation(t *testing.T) {
	provider := &mockProvider{name: "mock", art: testPNG(t, 64, 64, false)}
	idx, engine := batchFixture(t, provider)
	insertPkg(t, idx, 1, "god", "11111111", "Alpha Game")
	insertPkg(t, idx, 2, "god", "22222222", "Beta Game")
	// Simulate a crashed process: running job, one running and one pending item.
	now := time.Now().UnixMilli()
	if _, err := idx.db.Exec(`INSERT INTO metadata_jobs
	 (id,mode,status,concurrency,total,created_ms,started_ms)
	 VALUES(7,'all','running',2,2,?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.db.Exec(`INSERT INTO metadata_job_items(job_id,title_id,name,status)
	 VALUES(7,'11111111','Alpha Game','running'),(7,'22222222','Beta Game','pending')`); err != nil {
		t.Fatal(err)
	}
	engine.Close()
	engine2, err := NewBatchEngine(idx, func(ctx context.Context) ([]BatchProvider, error) {
		return []BatchProvider{provider}, nil
	}, BatchEngineOptions{BackoffBase: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer engine2.Close()
	job, err := idx.BatchJob(t.Context(), 7)
	if err != nil || job.Status != "interrupted" || job.Running != 0 || job.Remaining != 2 {
		t.Fatalf("reconciled job: %+v %v", job, err)
	}
	if _, err := engine2.Resume(t.Context(), 7); err != nil {
		t.Fatal(err)
	}
	job = waitJob(t, idx, 7, "completed")
	if job.Success != 2 {
		t.Fatalf("resumed interrupted job: %+v", job)
	}
}

func TestBatchNoProvidersAndValidation(t *testing.T) {
	idx, engine := batchFixture(t) // no providers resolved
	insertPkg(t, idx, 1, "god", "11111111", "Alpha Game")
	if _, err := engine.Start(t.Context(), BatchRequest{Mode: BatchModeAll}); !errors.Is(err, ErrNoProviders) {
		t.Fatalf("start err = %v, want no providers", err)
	}
	if jobs, _ := idx.BatchJobs(t.Context(), 10); len(jobs) != 0 {
		t.Fatalf("job created without providers: %+v", jobs)
	}
	if _, err := engine.Start(t.Context(), BatchRequest{Mode: "bogus"}); !errors.Is(err, ErrBatchInvalid) {
		t.Fatalf("bogus mode err = %v", err)
	}
	if _, err := engine.Start(t.Context(), BatchRequest{Mode: BatchModeSelected}); !errors.Is(err, ErrBatchInvalid) {
		t.Fatalf("selected without ids err = %v", err)
	}
}

func TestBatchSettingsAndAutoRetrieve(t *testing.T) {
	provider := &mockProvider{name: "mock", art: testPNG(t, 64, 64, false)}
	idx, engine := batchFixture(t, provider)
	insertPkg(t, idx, 1, "god", "11111111", "Alpha Game")

	settings, err := idx.BatchSettings(t.Context())
	if err != nil || settings.AutoRetrieveMissing || settings.Concurrency != 2 ||
		settings.RequestTimeoutSeconds != 30 {
		t.Fatalf("defaults: %+v %v", settings, err)
	}
	// Opt-in default off: no job after a scan.
	engine.MaybeAutoRetrieve(t.Context())
	if jobs, _ := idx.BatchJobs(t.Context(), 10); len(jobs) != 0 {
		t.Fatalf("auto-retrieve ran while disabled: %+v", jobs)
	}
	settings.AutoRetrieveMissing = true
	settings.ProviderPriority = []string{"romm", "xboxunity", "xbox-cdn"}
	if err := idx.SetBatchSettings(t.Context(), settings); err != nil {
		t.Fatal(err)
	}
	engine.MaybeAutoRetrieve(t.Context())
	jobs, _ := idx.BatchJobs(t.Context(), 10)
	if len(jobs) != 1 || jobs[0].Mode != BatchModeMissingCovers || jobs[0].Trigger != "scan" {
		t.Fatalf("auto-retrieve job: %+v", jobs)
	}
	waitJob(t, idx, jobs[0].ID, "completed")
	// Nothing missing now: a second scan creates no job.
	engine.MaybeAutoRetrieve(t.Context())
	if jobs, _ := idx.BatchJobs(t.Context(), 10); len(jobs) != 1 {
		t.Fatalf("auto-retrieve with nothing missing: %+v", jobs)
	}
	bad := settings
	bad.Concurrency = 99
	if err := idx.SetBatchSettings(t.Context(), bad); !errors.Is(err, ErrBatchInvalid) {
		t.Fatalf("bad concurrency err = %v", err)
	}
	bad = settings
	bad.ProviderPriority = []string{"romm", "romm"}
	if err := idx.SetBatchSettings(t.Context(), bad); !errors.Is(err, ErrBatchInvalid) {
		t.Fatalf("duplicate priority err = %v", err)
	}
}

func TestBatchProviderPriorityFallback(t *testing.T) {
	first := &mockProvider{name: "first", art: testPNG(t, 64, 64, false)}
	first.fn = func(ctx context.Context, titleID string) (BatchLookup, error) {
		return BatchLookup{}, &BatchError{Kind: "not_found"}
	}
	second := &mockProvider{name: "second", art: testPNG(t, 64, 64, false)}
	idx, engine := batchFixture(t, first, second)
	insertPkg(t, idx, 1, "god", "11111111", "Alpha Game")
	job, err := engine.Start(t.Context(), BatchRequest{Mode: BatchModeMetadataOnly})
	if err != nil {
		t.Fatal(err)
	}
	job = waitJob(t, idx, job.ID, "completed")
	if job.Success != 1 {
		t.Fatalf("fallback job: %+v", job)
	}
	items, _, _ := idx.BatchItems(t.Context(), job.ID, "", 10, 0)
	if items[0].Provider != "second" || !items[0].MetadataOK || items[0].ArtworkStored != 0 {
		t.Fatalf("fallback item: %+v", items[0])
	}
	if arts, _ := idx.ListArtwork(t.Context(), "11111111"); len(arts) != 0 {
		t.Fatalf("metadata-only stored artwork: %+v", arts)
	}
}

func TestMigrationV4ToV5(t *testing.T) {
	root, data := t.TempDir(), t.TempDir()
	putFixture(t, root, "a", []byte{1})
	idx := openFixture(t, data, root)
	mustScan(t, idx, Options{})
	// Phase 5A state that must survive: provider config, settings, overlay.
	if err := idx.SetProviderConfig(t.Context(), ProviderConfig{
		Name: "romm", Enabled: true, BaseURL: "http://127.0.0.1:9", Username: "operator",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.SetUserTitle(t.Context(), "4E4D080B", "Kept Title"); err != nil {
		t.Fatal(err)
	}
	// Simulate a Phase 5A (schema v4) catalog.
	if _, err := idx.db.Exec(`DROP TABLE iso_candidates; DROP TABLE conversion_job_items; DROP TABLE conversion_jobs; DROP TABLE conversion_outputs; DROP TABLE title_update_job_items; DROP TABLE title_update_jobs; DROP TABLE title_updates; DROP TABLE title_update_checks; DROP TABLE metadata_job_items; DROP TABLE metadata_jobs;
	 PRAGMA user_version=4`); err != nil {
		t.Fatal(err)
	}
	idx.Close()
	idx = openFixture(t, data, root)
	defer idx.Close()
	var version int
	if err := idx.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 8 {
		t.Fatalf("version = %d %v", version, err)
	}
	cfg, ok, err := idx.ProviderConfig(t.Context(), "romm")
	if err != nil || !ok || !cfg.Enabled || cfg.Username != "operator" {
		t.Fatalf("provider config lost: %+v %v %v", cfg, ok, err)
	}
	meta, ok, err := idx.TitleMetadata(t.Context(), "4E4D080B")
	if err != nil || !ok || meta.UserTitle != "Kept Title" {
		t.Fatalf("overlay lost: %+v %v %v", meta, ok, err)
	}
	if jobs, err := idx.BatchJobs(t.Context(), 10); err != nil || len(jobs) != 0 {
		t.Fatalf("batch tables after upgrade: %+v %v", jobs, err)
	}
	settings, err := idx.BatchSettings(t.Context())
	if err != nil || settings.AutoRetrieveMissing {
		t.Fatalf("settings defaults after upgrade: %+v %v", settings, err)
	}
}
