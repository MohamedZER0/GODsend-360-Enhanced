package library

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	tuTestTitle = "4E4D080B"
	tuTestMedia = "0ABC1234"
)

// syntheticTU builds a realistic STFS title-update header fixture:
// content type 000B0000, execution version = base version, packed TUPD.
func syntheticTU(tuNumber, baseVersion uint32, contentID string) []byte {
	h := syntheticHeader(0xb0000, 0)
	be.PutUint32(h[0x358:], baseVersion)
	be.PutUint32(h[0x35c:], baseVersion)
	copy(h[0x971a:], "TUPD")
	be.PutUint32(h[0x9722:], tuNumber<<8|baseVersion)
	if contentID != "" {
		for i := 0; i < 20 && i*2+2 <= len(contentID); i++ {
			var v int
			fmt.Sscanf(contentID[i*2:i*2+2], "%02x", &v)
			h[0x32c+i] = byte(v)
		}
	}
	return h
}

const tuTestContentID = "AABBCCDDEEFF00112233445566778899AABBCCDD"

type fakeTUProvider struct {
	name      string
	cands     []TitleUpdateCandidate
	payload   []byte
	listErr   error
	filename  string
	block     atomic.Bool
	listCalls atomic.Int32
	fetchCall atomic.Int32
}

func (f *fakeTUProvider) Name() string { return f.name }
func (f *fakeTUProvider) ListTitleUpdates(ctx context.Context, titleID string) ([]TitleUpdateCandidate, error) {
	f.listCalls.Add(1)
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.cands, nil
}
func (f *fakeTUProvider) FetchTitleUpdate(ctx context.Context, cand TitleUpdateCandidate, maxBytes int64, w io.Writer, progress func(done, total int64)) (TitleUpdateFetchResult, error) {
	f.fetchCall.Add(1)
	if f.block.Load() {
		_, _ = w.Write(f.payload[:100])
		<-ctx.Done()
		return TitleUpdateFetchResult{}, ctx.Err()
	}
	if progress != nil {
		progress(int64(len(f.payload))/2, int64(len(f.payload)))
	}
	if _, err := w.Write(f.payload); err != nil {
		return TitleUpdateFetchResult{}, err
	}
	name := f.filename
	if name == "" {
		name = "tu00000002_00000000"
	}
	return TitleUpdateFetchResult{Filename: name, SourceHost: "example.test", Bytes: int64(len(f.payload))}, nil
}

func tuFixture(t *testing.T, providers []TitleUpdateProvider, downloads string) (*Index, *TitleUpdateEngine) {
	t.Helper()
	root := t.TempDir()
	base := syntheticHeader(0x7000, 1)
	be.PutUint32(base[0x358:], 2)
	be.PutUint32(base[0x35c:], 2)
	putFixture(t, root, "game", base)
	putFixture(t, root, "game.data/Data0000", []byte("segment"))
	putFixture(t, root, "Cache/TU_local", syntheticTU(5, 2, tuTestContentID))
	idx, err := Open(t.TempDir(), root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { idx.Close() })
	if _, err := idx.Scan(t.Context(), Options{}); err != nil {
		t.Fatal(err)
	}
	if downloads == "" {
		downloads = t.TempDir()
	}
	engine, err := NewTitleUpdateEngine(idx, func(ctx context.Context) ([]TitleUpdateProvider, error) {
		return providers, nil
	}, TitleUpdateEngineOptions{DownloadsDir: downloads})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)
	return idx, engine
}

func waitTUJob(t *testing.T, e *TitleUpdateEngine, id int64, statuses ...string) TitleUpdateJob {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		job, err := e.Job(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		for _, status := range statuses {
			if job.Status == status {
				return job
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	job, _ := e.Job(t.Context(), id)
	t.Fatalf("job %d stuck: %+v", id, job)
	return job
}

func compatibleCandidate(payload []byte) TitleUpdateCandidate {
	return TitleUpdateCandidate{
		Ref: "23768", TitleID: tuTestTitle, MediaID: tuTestMedia,
		BaseVersion: 2, TUNumber: 18, RawVersion: 18, Name: "Example Game",
		Size: int64(len(payload)), ContentID: tuTestContentID, SourceHost: "example.test",
	}
}

func checkAndGetUpdate(t *testing.T, e *TitleUpdateEngine) TitleUpdate {
	t.Helper()
	job, err := e.StartCheck(t.Context(), []string{tuTestTitle}, false)
	if err != nil {
		t.Fatal(err)
	}
	if done := waitTUJob(t, e, job.ID, "completed", "failed"); done.Status != "completed" || done.Success != 1 {
		t.Fatalf("check job = %+v", done)
	}
	title, err := e.Title(t.Context(), tuTestTitle)
	if err != nil {
		t.Fatal(err)
	}
	if len(title.Updates) == 0 {
		t.Fatal("no updates discovered")
	}
	return title.Updates[0]
}

func TestTitleUpdateCheckDownloadVerify(t *testing.T) {
	payload := syntheticTU(18, 2, tuTestContentID)
	provider := &fakeTUProvider{name: "xboxunity", payload: payload,
		cands: []TitleUpdateCandidate{compatibleCandidate(payload)}}
	downloads := t.TempDir()
	_, engine := tuFixture(t, []TitleUpdateProvider{provider}, downloads)

	update := checkAndGetUpdate(t, engine)
	if update.Compatibility != "compatible" || update.Status != "available" || update.TUNumber != 18 {
		t.Fatalf("update = %+v", update)
	}
	title, err := engine.Title(t.Context(), tuTestTitle)
	if err != nil {
		t.Fatal(err)
	}
	if len(title.Bases) != 1 || len(title.LocalUpdates) != 1 ||
		title.LocalUpdates[0].TUNumber != 5 || title.LocalUpdates[0].Compatibility != "compatible" ||
		!title.LocalUpdates[0].Confirmed || !title.LocalUpdates[0].LegacyCache ||
		title.CheckStatus != "ok" || title.CheckedMS == 0 {
		t.Fatalf("title = %+v", title)
	}
	games, err := engine.Games(t.Context(), "", "compatible")
	if err != nil || len(games) != 1 || games[0].CompatibleCount != 1 || games[0].LocalUpdateCount != 1 ||
		len(games[0].MediaIDs) != 1 || games[0].MediaIDs[0] != tuTestMedia {
		t.Fatalf("games = %+v err=%v", games, err)
	}

	job, err := engine.StartDownload(t.Context(), []int64{update.ID}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if done := waitTUJob(t, engine, job.ID, "completed", "failed"); done.Status != "completed" || done.Success != 1 {
		t.Fatalf("download job = %+v", done)
	}
	staged := filepath.Join(downloads, "title-updates", tuTestTitle, "tu00000002_00000000")
	data, err := os.ReadFile(staged)
	if err != nil || len(data) != len(payload) {
		t.Fatalf("staged file: %v len=%d", err, len(data))
	}
	title, _ = engine.Title(t.Context(), tuTestTitle)
	got := title.Updates[0]
	if got.Status != "downloaded" || got.Verification != "verified" || got.SHA256 == "" ||
		got.Filename != "tu00000002_00000000" || got.DownloadedMS == 0 {
		t.Fatalf("downloaded update = %+v", got)
	}
	summary, err := engine.Summary(t.Context())
	if err != nil || !summary.DownloadsAvailable || summary.GamesChecked != 1 ||
		summary.GamesWithLocalUpdates != 1 || summary.GamesWithCompatibleUpdates != 1 ||
		summary.PendingDownloads != 0 || summary.FailedDownloads != 0 {
		t.Fatalf("summary = %+v err=%v", summary, err)
	}
	verify, err := engine.Verify(t.Context(), update.ID)
	if err != nil || verify.Verification != "verified" || verify.SHA256 != got.SHA256 {
		t.Fatalf("verify = %+v err=%v", verify, err)
	}
	// Tampering is detected by rehash.
	f, err := os.OpenFile(staged, os.O_WRONLY, 0644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte{0xFF}, int64(len(payload)-1)); err != nil {
		t.Fatal(err)
	}
	f.Close()
	verify, err = engine.Verify(t.Context(), update.ID)
	if err != nil || verify.Verification != "failed" || verify.ErrorKind != "hash_mismatch" {
		t.Fatalf("tamper verify = %+v err=%v", verify, err)
	}
}

func TestTitleUpdateDownloadGates(t *testing.T) {
	payload := syntheticTU(18, 2, tuTestContentID)
	unknown := compatibleCandidate(payload)
	unknown.Ref, unknown.MediaID, unknown.TUNumber, unknown.RawVersion = "ia-1", "", 0, 0
	incompatible := compatibleCandidate(payload)
	incompatible.Ref, incompatible.MediaID = "999", "11111111"
	provider := &fakeTUProvider{name: "xboxunity", payload: payload,
		cands: []TitleUpdateCandidate{compatibleCandidate(payload), unknown, incompatible}}
	_, engine := tuFixture(t, []TitleUpdateProvider{provider}, "")
	checkAndGetUpdate(t, engine)
	title, _ := engine.Title(t.Context(), tuTestTitle)
	byRef := map[string]TitleUpdate{}
	for _, u := range title.Updates {
		byRef[u.ProviderRef] = u
	}
	if byRef["ia-1"].Compatibility != "unknown" || byRef["999"].Compatibility != "incompatible" {
		t.Fatalf("compat = %+v", title.Updates)
	}
	ctx := t.Context()
	if _, err := engine.StartDownload(ctx, []int64{byRef["999"].ID}, false, true); !errors.Is(err, ErrTUIncompatible) {
		t.Fatalf("incompatible download err = %v", err)
	}
	if _, err := engine.StartDownload(ctx, []int64{byRef["ia-1"].ID}, false, false); !errors.Is(err, ErrTUIncompatible) {
		t.Fatalf("unknown without override err = %v", err)
	}
	if _, err := engine.StartDownload(ctx, []int64{byRef["23768"].ID, byRef["ia-1"].ID}, false, true); !errors.Is(err, ErrTUConfirmation) {
		t.Fatalf("batch without confirm err = %v", err)
	}
	if _, err := engine.StartDownload(ctx, []int64{424242}, false, false); err == nil {
		t.Fatal("missing update accepted")
	}
	// Unknown with explicit override downloads and header-validates.
	job, err := engine.StartDownload(ctx, []int64{byRef["ia-1"].ID}, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if done := waitTUJob(t, engine, job.ID, "completed", "failed"); done.Success != 1 {
		t.Fatalf("unknown download job = %+v", done)
	}
	title, _ = engine.Title(t.Context(), tuTestTitle)
	for _, u := range title.Updates {
		if u.ProviderRef == "ia-1" && (u.Status != "downloaded" || u.TUNumber != 18 || u.MediaID != tuTestMedia) {
			t.Fatalf("unknown after download = %+v", u)
		}
	}
}

func TestTitleUpdateProviderDisabledAndDownloadsUnavailable(t *testing.T) {
	// No providers resolved: checks refuse, reads still work.
	_, engine := tuFixture(t, nil, "")
	if _, err := engine.StartCheck(t.Context(), []string{tuTestTitle}, false); !errors.Is(err, ErrTUProviderDisabled) {
		t.Fatalf("check err = %v", err)
	}
	if games, err := engine.Games(t.Context(), "", "all"); err != nil || len(games) != 1 {
		t.Fatalf("games = %+v err=%v", games, err)
	}

	// Downloads absent: checks work, downloads/imports disabled.
	payload := syntheticTU(18, 2, tuTestContentID)
	provider := &fakeTUProvider{name: "xboxunity", payload: payload,
		cands: []TitleUpdateCandidate{compatibleCandidate(payload)}}
	_, engine = tuFixture(t, []TitleUpdateProvider{provider}, filepath.Join(t.TempDir(), "absent"))
	update := checkAndGetUpdate(t, engine)
	if _, err := engine.StartDownload(t.Context(), []int64{update.ID}, false, false); !errors.Is(err, ErrTUDownloadsUnavailable) {
		t.Fatalf("download err = %v", err)
	}
	summary, err := engine.Summary(t.Context())
	if err != nil || summary.DownloadsAvailable || summary.GamesChecked != 1 {
		t.Fatalf("summary = %+v err=%v", summary, err)
	}
	if imports, available, err := engine.Imports(t.Context()); err != nil || available || len(imports) != 0 {
		t.Fatalf("imports = %+v %v %v", imports, available, err)
	}
	if _, err := engine.Import(t.Context(), "tu00000002_00000000"); !errors.Is(err, ErrTUDownloadsUnavailable) {
		t.Fatalf("import err = %v", err)
	}
}

func TestTitleUpdateDuplicateAndMismatchRetry(t *testing.T) {
	payload := syntheticTU(18, 2, tuTestContentID)
	second := compatibleCandidate(payload)
	second.Ref = "23769"
	provider := &fakeTUProvider{name: "xboxunity", payload: payload,
		cands: []TitleUpdateCandidate{compatibleCandidate(payload), second}}
	_, engine := tuFixture(t, []TitleUpdateProvider{provider}, "")
	checkAndGetUpdate(t, engine)
	title, _ := engine.Title(t.Context(), tuTestTitle)
	job, err := engine.StartDownload(t.Context(), []int64{title.Updates[0].ID}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	waitTUJob(t, engine, job.ID, "completed")
	// Same ContentID under another ref: duplicate, no second fetch.
	job, err = engine.StartDownload(t.Context(), []int64{title.Updates[1].ID}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	waitTUJob(t, engine, job.ID, "completed")
	if provider.fetchCall.Load() != 1 {
		t.Fatalf("fetch calls = %d", provider.fetchCall.Load())
	}
	title, _ = engine.Title(t.Context(), tuTestTitle)
	if title.Updates[1].Status != "duplicate" {
		t.Fatalf("duplicate = %+v", title.Updates[1])
	}

	// ContentID mismatch fails, removes the part, and retry can succeed.
	badPayload := syntheticTU(18, 2, "1111111111111111111111111111111111111111")
	provider2 := &fakeTUProvider{name: "xboxunity", payload: badPayload,
		cands: []TitleUpdateCandidate{compatibleCandidate(badPayload)}}
	downloads := t.TempDir()
	_, engine2 := tuFixture(t, []TitleUpdateProvider{provider2}, downloads)
	update := checkAndGetUpdate(t, engine2)
	job, err = engine2.StartDownload(t.Context(), []int64{update.ID}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if done := waitTUJob(t, engine2, job.ID, "completed", "failed"); done.Failed != 1 {
		t.Fatalf("mismatch job = %+v", done)
	}
	items, _ := engine2.JobItems(t.Context(), job.ID)
	if len(items) != 1 || items[0].ErrorKind != "content_id_mismatch" {
		t.Fatalf("items = %+v", items)
	}
	entries, _ := os.ReadDir(filepath.Join(downloads, "title-updates", tuTestTitle))
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".part") {
			t.Fatalf("part left behind: %s", entry.Name())
		}
	}
	provider2.payload = payload
	job, err = engine2.RetryFailed(t.Context(), job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done := waitTUJob(t, engine2, job.ID, "completed", "failed"); done.Success != 1 {
		t.Fatalf("retry job = %+v", done)
	}
}

func TestTitleUpdatePauseCancelResume(t *testing.T) {
	payload := syntheticTU(18, 2, tuTestContentID)
	provider := &fakeTUProvider{name: "xboxunity", payload: payload,
		cands: []TitleUpdateCandidate{compatibleCandidate(payload)}}
	downloads := t.TempDir()
	_, engine := tuFixture(t, []TitleUpdateProvider{provider}, downloads)
	update := checkAndGetUpdate(t, engine)

	provider.block.Store(true)
	job, err := engine.StartDownload(t.Context(), []int64{update.ID}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for provider.fetchCall.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	paused, err := engine.Pause(t.Context(), job.ID)
	if err != nil || paused.Status != "paused" || paused.Pending != 1 {
		t.Fatalf("paused = %+v err=%v", paused, err)
	}
	if _, err := os.Stat(filepath.Join(downloads, "title-updates", tuTestTitle,
		fmt.Sprintf(".update-%d.part", update.ID))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("part remains after pause: %v", err)
	}
	// A second job cannot start while one is paused.
	if _, err := engine.StartCheck(t.Context(), []string{tuTestTitle}, false); !errors.Is(err, ErrTUBusy) {
		t.Fatalf("busy err = %v", err)
	}
	provider.block.Store(false)
	if _, err := engine.Resume(t.Context(), job.ID); err != nil {
		t.Fatal(err)
	}
	if done := waitTUJob(t, engine, job.ID, "completed", "failed"); done.Success != 1 {
		t.Fatalf("resumed job = %+v", done)
	}

	// Cancel path on a fresh update.
	provider.cands = []TitleUpdateCandidate{{Ref: "555", TitleID: tuTestTitle, MediaID: tuTestMedia,
		BaseVersion: 2, TUNumber: 19, RawVersion: 19, Size: int64(len(payload)),
		ContentID: "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB", SourceHost: "example.test"}}
	provider.payload = syntheticTU(19, 2, "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB")
	update = checkAndGetUpdate(t, engine)
	// checkAndGetUpdate returns first by provider/tu order; find ref 555.
	title, _ := engine.Title(t.Context(), tuTestTitle)
	for _, u := range title.Updates {
		if u.ProviderRef == "555" {
			update = u
		}
	}
	provider.block.Store(true)
	job, err = engine.StartDownload(t.Context(), []int64{update.ID}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for provider.fetchCall.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancelled, err := engine.Cancel(t.Context(), job.ID)
	if err != nil || cancelled.Status != "cancelled" || cancelled.Skipped != 1 {
		t.Fatalf("cancelled = %+v err=%v", cancelled, err)
	}
	title, _ = engine.Title(t.Context(), tuTestTitle)
	for _, u := range title.Updates {
		if u.ProviderRef == "555" && u.Status != "available" {
			t.Fatalf("cancelled update status = %+v", u)
		}
	}
	if _, err := engine.Pause(t.Context(), job.ID); !errors.Is(err, ErrTUTransition) {
		t.Fatalf("pause cancelled err = %v", err)
	}
}

func TestTitleUpdateRestartReconcileAndSpace(t *testing.T) {
	payload := syntheticTU(18, 2, tuTestContentID)
	provider := &fakeTUProvider{name: "xboxunity", payload: payload,
		cands: []TitleUpdateCandidate{compatibleCandidate(payload)}}
	downloads := t.TempDir()
	idx, engine := tuFixture(t, []TitleUpdateProvider{provider}, downloads)
	update := checkAndGetUpdate(t, engine)
	// Simulate a crashed download job.
	now := tuNowMS()
	res, err := idx.db.Exec(`INSERT INTO title_update_jobs(kind,status,total,created_ms,started_ms)
	 VALUES('download','running',1,?,?)`, now, now)
	if err != nil {
		t.Fatal(err)
	}
	jobID, _ := res.LastInsertId()
	if _, err := idx.db.Exec(`INSERT INTO title_update_job_items
	 (job_id,item_key,title_id,update_id,status,bytes_total,updated_ms) VALUES(?,?,?,?, 'running',?,?)`,
		jobID, fmt.Sprint(update.ID), tuTestTitle, update.ID, len(payload), now); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.db.Exec("UPDATE title_updates SET status='downloading' WHERE id=?", update.ID); err != nil {
		t.Fatal(err)
	}
	partDir := filepath.Join(downloads, "title-updates", tuTestTitle)
	if err := os.MkdirAll(partDir, 0755); err != nil {
		t.Fatal(err)
	}
	part := filepath.Join(partDir, fmt.Sprintf(".update-%d.part", update.ID))
	if err := os.WriteFile(part, []byte("partial"), 0644); err != nil {
		t.Fatal(err)
	}
	engine.Close()
	engine2, err := NewTitleUpdateEngine(idx, func(ctx context.Context) ([]TitleUpdateProvider, error) {
		return []TitleUpdateProvider{provider}, nil
	}, TitleUpdateEngineOptions{DownloadsDir: downloads})
	if err != nil {
		t.Fatal(err)
	}
	defer engine2.Close()
	job, err := engine2.Job(t.Context(), jobID)
	if err != nil || job.Status != "interrupted" || job.Pending != 1 {
		t.Fatalf("reconciled job = %+v err=%v", job, err)
	}
	if _, err := os.Stat(part); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale part remains: %v", err)
	}
	if _, err := engine2.Resume(t.Context(), jobID); err != nil {
		t.Fatal(err)
	}
	if done := waitTUJob(t, engine2, jobID, "completed", "failed"); done.Success != 1 {
		t.Fatalf("resumed after restart = %+v", done)
	}

	// Disk-space gate via the seam.
	provider3 := &fakeTUProvider{name: "xboxunity", payload: payload,
		cands: []TitleUpdateCandidate{compatibleCandidate(payload)}}
	idx3, engine3 := tuFixture(t, []TitleUpdateProvider{provider3}, "")
	_ = idx3
	engine3.opts.FreeBytes = func(dir string) (int64, bool) { return 1024, true }
	update3 := checkAndGetUpdate(t, engine3)
	if _, err := engine3.StartDownload(t.Context(), []int64{update3.ID}, false, false); !errors.Is(err, ErrTUInsufficientSpace) {
		t.Fatalf("space err = %v", err)
	}
}

func TestTitleUpdateImportAndSymlinkSafety(t *testing.T) {
	payload := syntheticTU(18, 2, tuTestContentID)
	downloads := t.TempDir()
	_, engine := tuFixture(t, nil, downloads)
	imports := filepath.Join(downloads, "imports")
	if err := os.MkdirAll(imports, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(imports, "tu00000002_00000000"), payload, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(imports, "tu00000002_00000000"), filepath.Join(imports, "tu_link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(imports, "tu_bad"), []byte("not a package"), 0644); err != nil {
		t.Fatal(err)
	}
	list, available, err := engine.Imports(t.Context())
	if err != nil || !available || len(list) != 2 {
		t.Fatalf("imports = %+v %v %v", list, available, err)
	}
	for _, name := range []string{"../tu00000002_00000000", "a/b", `a\b`, "..", "tu_link", "tu_bad", "missing"} {
		if _, err := engine.Import(t.Context(), name); err == nil {
			t.Errorf("import %q accepted", name)
		}
	}
	imported, err := engine.Import(t.Context(), "tu00000002_00000000")
	if err != nil {
		t.Fatal(err)
	}
	if imported.Provider != "local-import" || imported.Status != "downloaded" ||
		imported.Verification != "verified" || imported.TUNumber != 18 ||
		imported.Compatibility != "compatible" {
		t.Fatalf("imported = %+v", imported)
	}
	if _, err := os.Stat(filepath.Join(imports, "tu00000002_00000000")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("import source remains: %v", err)
	}
	if _, err := os.Stat(filepath.Join(downloads, "title-updates", tuTestTitle, "tu00000002_00000000")); err != nil {
		t.Fatalf("staged import missing: %v", err)
	}
	// Re-importing identical bytes is idempotent.
	if err := os.WriteFile(filepath.Join(imports, "tu00000002_00000000"), payload, 0644); err != nil {
		t.Fatal(err)
	}
	again, err := engine.Import(t.Context(), "tu00000002_00000000")
	if err != nil || again.ID != imported.ID {
		t.Fatalf("re-import = %+v err=%v", again, err)
	}

	// A symlinked staging title directory is rejected, never followed.
	provider := &fakeTUProvider{name: "xboxunity", payload: syntheticTU(19, 2, "CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC"),
		cands: []TitleUpdateCandidate{{Ref: "777", TitleID: tuTestTitle, MediaID: tuTestMedia,
			BaseVersion: 2, TUNumber: 19, RawVersion: 19, Size: int64(len(payload)),
			ContentID: "CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC", SourceHost: "example.test"}}}
	downloads2 := t.TempDir()
	_, engine2 := tuFixture(t, []TitleUpdateProvider{provider}, downloads2)
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(downloads2, "title-updates"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(downloads2, "title-updates", tuTestTitle)); err != nil {
		t.Fatal(err)
	}
	update := checkAndGetUpdate(t, engine2)
	job, err := engine2.StartDownload(t.Context(), []int64{update.ID}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if done := waitTUJob(t, engine2, job.ID, "completed", "failed"); done.Failed != 1 {
		t.Fatalf("symlink job = %+v", done)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("wrote through symlink: %v", entries)
	}
}

func TestTitleUpdateCheckPartialAndSettings(t *testing.T) {
	payload := syntheticTU(18, 2, tuTestContentID)
	good := &fakeTUProvider{name: "xboxunity", payload: payload,
		cands: []TitleUpdateCandidate{compatibleCandidate(payload)}}
	bad := &fakeTUProvider{name: "internet-archive", listErr: &BatchError{Kind: "provider_unavailable"}}
	idx, engine := tuFixture(t, []TitleUpdateProvider{good, bad}, "")
	job, err := engine.StartCheck(t.Context(), nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if done := waitTUJob(t, engine, job.ID, "completed", "failed"); done.Success != 1 {
		t.Fatalf("partial check job = %+v", done)
	}
	title, _ := engine.Title(t.Context(), tuTestTitle)
	if title.CheckStatus != "partial" || title.CheckError != "provider_unavailable" {
		t.Fatalf("check status = %+v", title)
	}
	// All providers failing fails the item and records the check.
	engine2, err := NewTitleUpdateEngine(idx, func(ctx context.Context) ([]TitleUpdateProvider, error) {
		return []TitleUpdateProvider{bad}, nil
	}, TitleUpdateEngineOptions{DownloadsDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer engine2.Close()
	job, err = engine2.StartCheck(t.Context(), []string{tuTestTitle}, false)
	if err != nil {
		t.Fatal(err)
	}
	if done := waitTUJob(t, engine2, job.ID, "completed", "failed"); done.Failed != 1 {
		t.Fatalf("failed check job = %+v", done)
	}
	title, _ = engine2.Title(t.Context(), tuTestTitle)
	if title.CheckStatus != "failed" {
		t.Fatalf("check status = %+v", title)
	}
	if _, err := engine2.StartCheck(t.Context(), []string{"11111111"}, false); !errors.Is(err, ErrTUTitle) {
		t.Fatalf("unknown title err = %v", err)
	}

	settings, err := idx.TitleUpdateSettings(t.Context())
	if err != nil || settings.XboxUnityEnabled || settings.InternetArchiveEnabled || len(settings.ArchiveItems) != 0 {
		t.Fatalf("default settings = %+v err=%v", settings, err)
	}
	if _, err := idx.SetTitleUpdateSettings(t.Context(), TitleUpdateSettings{
		ArchiveItems: []string{"bad/item"},
	}); !errors.Is(err, ErrTUInvalid) {
		t.Fatalf("bad archive item err = %v", err)
	}
	saved, err := idx.SetTitleUpdateSettings(t.Context(), TitleUpdateSettings{
		XboxUnityEnabled: true, InternetArchiveEnabled: true,
		ArchiveItems: []string{"item-one", "item-one", " item-two "},
	})
	if err != nil || len(saved.ArchiveItems) != 2 {
		t.Fatalf("saved settings = %+v err=%v", saved, err)
	}
}

func TestMigrationV5ToV6(t *testing.T) {
	root, data := t.TempDir(), t.TempDir()
	putFixture(t, root, "a", []byte{1})
	idx := openFixture(t, data, root)
	mustScan(t, idx, Options{})
	if err := idx.SetProviderConfig(t.Context(), ProviderConfig{Name: "xboxunity", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.SetTitleUpdateSettings(t.Context(), TitleUpdateSettings{XboxUnityEnabled: true}); err != nil {
		t.Fatal(err)
	}
	// Simulate a Phase 5A.1 (schema v5) catalog. Settings live in
	// app_settings (schema 4) and must survive.
	if _, err := idx.db.Exec(`DROP TABLE iso_candidates; DROP TABLE conversion_job_items; DROP TABLE conversion_jobs; DROP TABLE conversion_outputs; DROP TABLE title_update_job_items; DROP TABLE title_update_jobs;
	 DROP TABLE title_updates; DROP TABLE title_update_checks; PRAGMA user_version=5`); err != nil {
		t.Fatal(err)
	}
	idx.Close()
	idx = openFixture(t, data, root)
	defer idx.Close()
	var version int
	if err := idx.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 8 {
		t.Fatalf("version = %d %v", version, err)
	}
	if p, err := idx.Query(t.Context(), Filter{}); err != nil || p.Total != 1 {
		t.Fatalf("catalog lost: %+v %v", p, err)
	}
	cfg, ok, err := idx.ProviderConfig(t.Context(), "xboxunity")
	if err != nil || !ok || !cfg.Enabled {
		t.Fatalf("provider config lost: %+v %v %v", cfg, ok, err)
	}
	settings, err := idx.TitleUpdateSettings(t.Context())
	if err != nil || !settings.XboxUnityEnabled {
		t.Fatalf("TU settings lost: %+v %v", settings, err)
	}
	var tables int
	if err := idx.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table'
	 AND name IN ('title_update_checks','title_updates','title_update_jobs','title_update_job_items')`).Scan(&tables); err != nil || tables != 4 {
		t.Fatalf("TU tables = %d %v", tables, err)
	}
}

func TestCandidateCompatibilityMatrix(t *testing.T) {
	base := Item{Kind: "god", TitleID: tuTestTitle, MediaID: tuTestMedia, Version: 2, Validation: "metadata-validated"}
	other := base
	other.MediaID = "11111111"
	good := TitleUpdate{TitleID: tuTestTitle, MediaID: tuTestMedia, BaseVersion: 2, TUNumber: 1}
	for _, tc := range []struct {
		bases []Item
		u     TitleUpdate
		want  string
	}{
		{[]Item{base}, good, "compatible"}, // TU1 vs base 2
		{[]Item{other, base}, good, "compatible"},
		{[]Item{other}, good, "incompatible"},
		{nil, good, "unknown"},
		{[]Item{base}, TitleUpdate{TitleID: tuTestTitle, BaseVersion: 2, TUNumber: 1}, "unknown"},
		{[]Item{base}, TitleUpdate{TitleID: tuTestTitle, MediaID: tuTestMedia, TUNumber: 1}, "unknown"},
		{[]Item{base}, TitleUpdate{TitleID: tuTestTitle, MediaID: tuTestMedia, BaseVersion: 2}, "unknown"},
		{[]Item{base}, TitleUpdate{TitleID: tuTestTitle, MediaID: tuTestMedia, BaseVersion: 3, TUNumber: 1}, "incompatible"},
	} {
		if got, reason := candidateCompatibility(tc.bases, tc.u); got != tc.want {
			t.Errorf("%+v vs %+v = %s (%s), want %s", tc.u, tc.bases, got, reason, tc.want)
		}
	}
	if sanitizeTUFileName("../../etc/passwd") != "passwd" ||
		sanitizeTUFileName("tu00000002_00000000") != "tu00000002_00000000" ||
		sanitizeTUFileName(`..\tu file.bin`) != "tu_file.bin" ||
		sanitizeTUFileName(".part") != "part" {
		t.Fatalf("sanitize: %q %q %q", sanitizeTUFileName("../../etc/passwd"),
			sanitizeTUFileName(`..\tu file.bin`), sanitizeTUFileName(".part"))
	}
}

// ---- Phase 5B.1 bulk downloads ---------------------------------------------

func tuPlanCandidate(ref string, tuNumber uint32, contentID string, size int64) TitleUpdateCandidate {
	return TitleUpdateCandidate{
		Ref: ref, TitleID: tuTestTitle, MediaID: tuTestMedia, BaseVersion: 2,
		TUNumber: tuNumber, RawVersion: tuNumber, Name: "Example Game",
		Size: size, ContentID: contentID, SourceHost: "example.test",
	}
}

func TestTitleUpdatePlanLatestAllAndSkips(t *testing.T) {
	payload := syntheticTU(18, 2, "1818181818181818181818181818181818181818")
	size := int64(len(payload))
	unknown := tuPlanCandidate("u1", 0, "", size)
	unknown.MediaID = ""
	incompatible := tuPlanCandidate("i1", 9, "9999999999999999999999999999999999999999", size)
	incompatible.MediaID = "11111111"
	xbox := &fakeTUProvider{name: "xboxunity", payload: payload, cands: []TitleUpdateCandidate{
		tuPlanCandidate("3", 3, "3333333333333333333333333333333333333333", 0),
		tuPlanCandidate("10", 10, "1010101010101010101010101010101010101010", size),
		tuPlanCandidate("18", 18, "1818181818181818181818181818181818181818", size),
		tuPlanCandidate("5", 5, "5555555555555555555555555555555555555555", size), // already local TU5
		tuPlanCandidate("12", 12, "1212121212121212121212121212121212121212", size),
		tuPlanCandidate("12b", 12, "1212121212121212121212121212121212121212", size),
		unknown, incompatible,
	}}
	archive := &fakeTUProvider{name: "internet-archive", payload: payload, cands: []TitleUpdateCandidate{
		tuPlanCandidate("ia-18", 18, "1818181818181818181818181818181818181818", 0),
	}}
	idx, engine := tuFixture(t, []TitleUpdateProvider{xbox, archive}, "")
	job, err := engine.StartCheck(t.Context(), []string{tuTestTitle}, false)
	if err != nil {
		t.Fatal(err)
	}
	waitTUJob(t, engine, job.ID, "completed")
	// TU12 (first ref) is already staged; its twin is duplicate content.
	if _, err := idx.db.Exec(`UPDATE title_updates SET status='downloaded'
	 WHERE provider='xboxunity' AND provider_ref='12'`); err != nil {
		t.Fatal(err)
	}

	latest, err := engine.PlanDownload(t.Context(), "latest-compatible", "selected", []string{tuTestTitle})
	if err != nil {
		t.Fatal(err)
	}
	if latest.UpdateCount != 1 || latest.GameCount != 1 || latest.TotalBytes != size ||
		latest.UnknownSizeCount != 0 || latest.Destination != "/downloads/title-updates" ||
		len(latest.Games) != 1 || len(latest.Games[0].Updates) != 1 ||
		latest.Games[0].Updates[0].TUNumber != 18 ||
		latest.Games[0].Updates[0].Provider != "xboxunity" {
		t.Fatalf("latest plan = %+v", latest)
	}
	if latest.Skipped.Unknown != 1 || latest.Skipped.Incompatible != 1 ||
		latest.Skipped.AlreadyLocal != 1 || latest.Skipped.AlreadyDownloaded != 1 ||
		latest.Skipped.Duplicate != 1 || latest.Skipped.NoCompatible != 0 {
		t.Fatalf("latest skipped = %+v", latest.Skipped)
	}
	again, err := engine.PlanDownload(t.Context(), "latest-compatible", "selected", []string{tuTestTitle})
	if err != nil || again.Hash != latest.Hash || len(latest.Hash) != 64 {
		t.Fatalf("hash unstable: %q vs %q err=%v", latest.Hash, again.Hash, err)
	}

	all, err := engine.PlanDownload(t.Context(), "all-compatible", "all", []string{"ignored"})
	if err != nil {
		t.Fatal(err)
	}
	// TU3 (unknown size), TU10, TU18; the archive TU18 twin dedupes
	// against the xboxunity record with the same ContentID.
	if all.UpdateCount != 3 || all.UnknownSizeCount != 1 || all.TotalBytes != 2*size ||
		all.Skipped.Duplicate != 2 || all.Hash == latest.Hash {
		t.Fatalf("all plan = %+v skipped=%+v", all, all.Skipped)
	}
	gotTU := []uint32{}
	for _, u := range all.Games[0].Updates {
		gotTU = append(gotTU, u.TUNumber)
		if u.TUNumber == 18 && u.Provider != "xboxunity" {
			t.Fatalf("dedupe kept wrong provider: %+v", u)
		}
	}
	if fmt.Sprint(gotTU) != "[3 10 18]" {
		t.Fatalf("all updates order = %v", gotTU)
	}

	for _, tc := range []struct {
		mode, scope string
		ids         []string
		want        error
	}{
		{"bogus", "all", nil, ErrTUInvalid},
		{"latest-compatible", "bogus", nil, ErrTUInvalid},
		{"latest-compatible", "selected", nil, ErrTUInvalid},
		{"latest-compatible", "selected", []string{"11111111"}, ErrTUTitle},
		{"latest-compatible", "selected", make([]string, 10001), ErrTUInvalid},
	} {
		if _, err := engine.PlanDownload(t.Context(), tc.mode, tc.scope, tc.ids); !errors.Is(err, tc.want) {
			t.Errorf("plan %s/%s err = %v, want %v", tc.mode, tc.scope, err, tc.want)
		}
	}

	// Confirm: hash mismatch refuses, matching hash downloads exactly
	// the previewed update.
	if _, err := engine.ConfirmPlan(t.Context(), "latest-compatible", "selected",
		[]string{tuTestTitle}, strings.Repeat("0", 64)); !errors.Is(err, ErrTUPlanChanged) {
		t.Fatalf("confirm mismatch err = %v", err)
	}
	download, err := engine.ConfirmPlan(t.Context(), "latest-compatible", "selected",
		[]string{tuTestTitle}, latest.Hash)
	if err != nil {
		t.Fatal(err)
	}
	done := waitTUJob(t, engine, download.ID, "completed", "failed")
	if done.Status != "completed" || done.Success != 1 || done.Percent != 100 ||
		done.EtaSeconds != 0 || done.UnknownSizeItems != 0 {
		t.Fatalf("confirm job = %+v", done)
	}
	items, err := engine.JobItems(t.Context(), download.ID)
	if err != nil || len(items) != 1 || items[0].TUNumber != 18 ||
		items[0].Provider != "xboxunity" || items[0].Filename == "" ||
		items[0].Name == "" || items[0].ErrorMessage != "" {
		t.Fatalf("confirm items = %+v err=%v", items, err)
	}
	// The previewed set changed (TU18 now downloaded, TU10 is latest).
	if _, err := engine.ConfirmPlan(t.Context(), "latest-compatible", "selected",
		[]string{tuTestTitle}, latest.Hash); !errors.Is(err, ErrTUPlanChanged) {
		t.Fatalf("re-confirm err = %v", err)
	}
}

func TestTitleUpdatePlanNothingAndRetryFailedDownloads(t *testing.T) {
	payload := syntheticTU(18, 2, "1818181818181818181818181818181818181818")
	unknown := tuPlanCandidate("u1", 0, "", int64(len(payload)))
	unknown.MediaID = ""
	incompatible := tuPlanCandidate("i1", 9, "9999999999999999999999999999999999999999", int64(len(payload)))
	incompatible.MediaID = "11111111"
	provider := &fakeTUProvider{name: "xboxunity", payload: payload, cands: []TitleUpdateCandidate{
		tuPlanCandidate("18", 18, "1818181818181818181818181818181818181818", int64(len(payload))),
		unknown, incompatible,
	}}
	idx, engine := tuFixture(t, []TitleUpdateProvider{provider}, "")
	checkAndGetUpdate(t, engine)

	// Nothing failed yet.
	if _, err := engine.RetryFailedDownloads(t.Context()); !errors.Is(err, ErrTUNothingToDownload) {
		t.Fatalf("retry with no failures err = %v", err)
	}
	if _, err := idx.db.Exec(`UPDATE title_updates SET status='failed',error_kind='provider_unavailable'`); err != nil {
		t.Fatal(err)
	}
	job, err := engine.RetryFailedDownloads(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if done := waitTUJob(t, engine, job.ID, "completed", "failed"); done.Success != 1 || done.Total != 1 {
		t.Fatalf("retry job = %+v", done)
	}
	if provider.fetchCall.Load() != 1 {
		t.Fatalf("fetch calls = %d, unknown/incompatible must not retry", provider.fetchCall.Load())
	}
	title, _ := engine.Title(t.Context(), tuTestTitle)
	for _, u := range title.Updates {
		switch u.ProviderRef {
		case "18":
			if u.Status != "downloaded" {
				t.Fatalf("retried update = %+v", u)
			}
		default:
			if u.Status != "failed" {
				t.Fatalf("excluded update changed: %+v", u)
			}
		}
	}
	// Only unknown/incompatible failures remain: nothing to retry.
	if _, err := engine.RetryFailedDownloads(t.Context()); !errors.Is(err, ErrTUNothingToDownload) {
		t.Fatalf("second retry err = %v", err)
	}

	// Confirming an empty (hash-matching) plan is nothing_to_download.
	empty, err := engine.PlanDownload(t.Context(), "latest-compatible", "selected", []string{tuTestTitle})
	if err != nil {
		t.Fatal(err)
	}
	if empty.UpdateCount != 0 || empty.Skipped.NoCompatible != 1 {
		t.Fatalf("empty plan = %+v", empty)
	}
	if _, err := engine.ConfirmPlan(t.Context(), "latest-compatible", "selected",
		[]string{tuTestTitle}, empty.Hash); !errors.Is(err, ErrTUNothingToDownload) {
		t.Fatalf("confirm empty err = %v", err)
	}
}

func TestTitleUpdateAutoDownloadAfterCheck(t *testing.T) {
	payload := syntheticTU(18, 2, "1818181818181818181818181818181818181818")
	unknown := tuPlanCandidate("u1", 0, "", int64(len(payload)))
	unknown.MediaID = ""
	newProvider := func(cands []TitleUpdateCandidate) *fakeTUProvider {
		return &fakeTUProvider{name: "xboxunity", payload: payload, cands: cands}
	}
	compatible := tuPlanCandidate("18", 18, "1818181818181818181818181818181818181818", int64(len(payload)))

	// Enabled: compatible downloads automatically, unknown never does.
	provider := newProvider([]TitleUpdateCandidate{compatible, unknown})
	idx, engine := tuFixture(t, []TitleUpdateProvider{provider}, "")
	settings, err := idx.TitleUpdateSettings(t.Context())
	if err != nil || settings.AutoDownloadCompatible {
		t.Fatalf("auto default = %+v err=%v", settings, err)
	}
	if _, err := idx.SetTitleUpdateSettings(t.Context(),
		TitleUpdateSettings{AutoDownloadCompatible: true}); err != nil {
		t.Fatal(err)
	}
	if settings, err = idx.TitleUpdateSettings(t.Context()); err != nil ||
		!settings.AutoDownloadCompatible {
		t.Fatalf("auto persisted = %+v err=%v", settings, err)
	}
	job, err := engine.StartCheck(t.Context(), []string{tuTestTitle}, false)
	if err != nil {
		t.Fatal(err)
	}
	waitTUJob(t, engine, job.ID, "completed")
	deadline := time.Now().Add(10 * time.Second)
	var download *TitleUpdateJob
	for time.Now().Before(deadline) && download == nil {
		jobs, err := engine.Jobs(t.Context(), 10)
		if err != nil {
			t.Fatal(err)
		}
		for i := range jobs {
			if jobs[i].Kind == "download" && jobs[i].Status == "completed" {
				download = &jobs[i]
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if download == nil || download.Success != 1 || provider.fetchCall.Load() != 1 {
		t.Fatalf("auto download job = %+v fetch=%d", download, provider.fetchCall.Load())
	}
	title, _ := engine.Title(t.Context(), tuTestTitle)
	for _, u := range title.Updates {
		if u.ProviderRef == "18" && u.Status != "downloaded" {
			t.Fatalf("auto-downloaded update = %+v", u)
		}
		if u.ProviderRef == "u1" && u.Status != "available" {
			t.Fatalf("unknown update auto-downloaded: %+v", u)
		}
	}

	// Disabled (default): check only, no download job.
	provider2 := newProvider([]TitleUpdateCandidate{compatible})
	_, engine2 := tuFixture(t, []TitleUpdateProvider{provider2}, "")
	job, err = engine2.StartCheck(t.Context(), []string{tuTestTitle}, false)
	if err != nil {
		t.Fatal(err)
	}
	waitTUJob(t, engine2, job.ID, "completed")
	time.Sleep(300 * time.Millisecond)
	if jobs, _ := engine2.Jobs(t.Context(), 10); len(jobs) != 1 || provider2.fetchCall.Load() != 0 {
		t.Fatalf("disabled auto created jobs = %+v fetch=%d", jobs, provider2.fetchCall.Load())
	}

	// Enabled but only unknown candidates: nothing downloads.
	provider3 := newProvider([]TitleUpdateCandidate{unknown})
	idx3, engine3 := tuFixture(t, []TitleUpdateProvider{provider3}, "")
	if _, err := idx3.SetTitleUpdateSettings(t.Context(),
		TitleUpdateSettings{AutoDownloadCompatible: true}); err != nil {
		t.Fatal(err)
	}
	job, err = engine3.StartCheck(t.Context(), []string{tuTestTitle}, false)
	if err != nil {
		t.Fatal(err)
	}
	waitTUJob(t, engine3, job.ID, "completed")
	time.Sleep(300 * time.Millisecond)
	if jobs, _ := engine3.Jobs(t.Context(), 10); len(jobs) != 1 || provider3.fetchCall.Load() != 0 {
		t.Fatalf("unknown-only auto created jobs = %+v fetch=%d", jobs, provider3.fetchCall.Load())
	}
}

func TestTitleUpdateJobProgressAndErrorMessages(t *testing.T) {
	if percent, eta := tuJobProgress(TitleUpdateJob{Kind: "download", Status: "running",
		Total: 2, Pending: 1, Running: 1, UnknownSizeItems: 1}); percent != -1 || eta != -1 {
		t.Fatalf("unknown-size progress = %d/%d", percent, eta)
	}
	if percent, eta := tuJobProgress(TitleUpdateJob{Kind: "download", Status: "running",
		Total: 1, Running: 1, BytesDone: 250, BytesTotal: 1000, SpeedBPS: 100}); percent != 25 || eta != 8 {
		t.Fatalf("download progress = %d/%d", percent, eta)
	}
	if percent, eta := tuJobProgress(TitleUpdateJob{Kind: "check", Status: "running",
		Total: 4, Success: 1, Failed: 1, Pending: 2}); percent != 50 || eta != -1 {
		t.Fatalf("check progress = %d/%d", percent, eta)
	}
	if TUErrorMessage("") != "" || TUErrorMessage("provider_unavailable") == "" ||
		TUErrorMessage("content_id_mismatch") == TUErrorMessage("bogus_kind") ||
		TUErrorMessage("bogus_kind") == "" {
		t.Fatal("error messages not mapped")
	}
}
