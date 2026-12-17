package nas

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"godsend/services/library"
)

type fakeTUProvider struct {
	payload []byte
	cands   []library.TitleUpdateCandidate
}

func (f fakeTUProvider) Name() string { return "xboxunity" }
func (f fakeTUProvider) ListTitleUpdates(ctx context.Context, titleID string) ([]library.TitleUpdateCandidate, error) {
	return f.cands, nil
}
func (f fakeTUProvider) FetchTitleUpdate(ctx context.Context, cand library.TitleUpdateCandidate, maxBytes int64, w io.Writer, progress func(done, total int64)) (library.TitleUpdateFetchResult, error) {
	if _, err := w.Write(f.payload); err != nil {
		return library.TitleUpdateFetchResult{}, err
	}
	return library.TitleUpdateFetchResult{Filename: "tu00000002_00000000", SourceHost: "xboxunity.net"}, nil
}

func tuHeaderFixture(content uint32, tuNumber uint32) []byte {
	h := phase5aHeader(content, 1, "Example Game")
	binary.BigEndian.PutUint32(h[0x354:], 0x0abc1234)
	binary.BigEndian.PutUint32(h[0x358:], 2)
	binary.BigEndian.PutUint32(h[0x35c:], 2)
	if content == 0xb0000 {
		copy(h[0x971a:], "TUPD")
		binary.BigEndian.PutUint32(h[0x9722:], tuNumber<<8|2)
		for i := 0; i < 20; i++ {
			h[0x32c+i] = 0xAB
		}
	}
	return h
}

func tuFixture(t *testing.T) (*library.Index, http.Handler, string) {
	t.Helper()
	root := t.TempDir()
	write := func(path string, data []byte) {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, 0444); err != nil {
			t.Fatal(err)
		}
	}
	write("game/disc1", tuHeaderFixture(0x7000, 0))
	write("game/disc1.data/Data0000", []byte("segment"))
	write("Cache/TU_local", tuHeaderFixture(0xb0000, 5))
	idx, err := library.Open(t.TempDir(), root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { idx.Close() })
	if _, err := idx.Scan(t.Context(), library.Options{}); err != nil {
		t.Fatal(err)
	}
	payload := tuHeaderFixture(0xb0000, 18)
	contentID := strings.Repeat("AB", 20)
	provider := fakeTUProvider{payload: payload, cands: []library.TitleUpdateCandidate{
		{Ref: "23768", TitleID: "4E4D080B", MediaID: "0ABC1234", BaseVersion: 2,
			TUNumber: 18, RawVersion: 18, Name: "Example Game", Size: int64(len(payload)),
			ContentID: contentID, SourceHost: "xboxunity.net"},
		{Ref: "999", TitleID: "4E4D080B", MediaID: "11111111", BaseVersion: 2,
			TUNumber: 3, RawVersion: 3, Size: int64(len(payload)), SourceHost: "xboxunity.net"},
	}}
	downloads := t.TempDir()
	engine, err := library.NewTitleUpdateEngine(idx, func(ctx context.Context) ([]library.TitleUpdateProvider, error) {
		return []library.TitleUpdateProvider{provider}, nil
	}, library.TitleUpdateEngineOptions{DownloadsDir: downloads})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)
	mux := http.NewServeMux()
	registerTitleUpdates(mux, idx, engine)
	return idx, mux, downloads
}

func tuDo(t *testing.T, mux http.Handler, method, path, body string, status int) *httptest.ResponseRecorder {
	t.Helper()
	return batchDo(t, mux, method, path, body, status)
}

func tuWaitJob(t *testing.T, mux http.Handler, id float64) map[string]any {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		w := tuDo(t, mux, "GET", fmt.Sprintf("/title-updates/jobs/%d", int64(id)), "", 200)
		var job map[string]any
		if json.Unmarshal(w.Body.Bytes(), &job) != nil {
			t.Fatal(w.Body.String())
		}
		switch job["status"] {
		case "completed", "failed", "cancelled":
			return job
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("job %v stuck", id)
	return nil
}

func TestTitleUpdateEndpoints(t *testing.T) {
	idx, mux, downloads := tuFixture(t)

	w := tuDo(t, mux, "GET", "/title-updates/summary", "", 200)
	var summary map[string]any
	if json.Unmarshal(w.Body.Bytes(), &summary) != nil ||
		summary["downloadsAvailable"] != true || summary["gamesWithLocalUpdates"] != float64(1) ||
		summary["activeJobId"] != float64(0) {
		t.Fatalf("summary = %s", w.Body.String())
	}
	w = tuDo(t, mux, "GET", "/title-updates/games?filter=local", "", 200)
	if !strings.Contains(w.Body.String(), `"titleId":"4E4D080B"`) ||
		!strings.Contains(w.Body.String(), `"localUpdateCount":1`) ||
		!strings.Contains(w.Body.String(), `"mediaIds":["0ABC1234"]`) {
		t.Fatalf("games = %s", w.Body.String())
	}
	tuDo(t, mux, "GET", "/title-updates/games?filter=bogus", "", 400)
	tuDo(t, mux, "GET", "/title-updates/titles/11111111", "", 404)
	tuDo(t, mux, "GET", "/title-updates/titles/nope", "", 400)

	// Settings round-trip with validation.
	w = tuDo(t, mux, "GET", "/title-updates/settings", "", 200)
	if !strings.Contains(w.Body.String(), `"xboxUnityTitleUpdatesEnabled":false`) ||
		!strings.Contains(w.Body.String(), `"xboxUnityProviderEnabled":false`) ||
		!strings.Contains(w.Body.String(), `"archiveItems":[]`) {
		t.Fatalf("settings = %s", w.Body.String())
	}
	w = tuDo(t, mux, "POST", "/title-updates/settings",
		`{"xboxUnityTitleUpdatesEnabled":true,"internetArchiveEnabled":true,"archiveItems":["item-one"]}`, 200)
	if !strings.Contains(w.Body.String(), `"archiveItems":["item-one"]`) {
		t.Fatalf("settings update = %s", w.Body.String())
	}
	tuDo(t, mux, "POST", "/title-updates/settings", `{"archiveItems":["bad/item"]}`, 400)
	tuDo(t, mux, "POST", "/title-updates/settings", `{"unknown":true}`, 400)
	if err := idx.SetProviderConfig(t.Context(), library.ProviderConfig{Name: "xboxunity", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	w = tuDo(t, mux, "GET", "/title-updates/settings", "", 200)
	if !strings.Contains(w.Body.String(), `"xboxUnityProviderEnabled":true`) {
		t.Fatalf("settings provider flag = %s", w.Body.String())
	}

	// Check, then inspect the title contract.
	w = tuDo(t, mux, "POST", "/title-updates/titles/4E4D080B/check", `{}`, 202)
	var job map[string]any
	if json.Unmarshal(w.Body.Bytes(), &job) != nil || job["kind"] != "check" {
		t.Fatalf("check job = %s", w.Body.String())
	}
	if done := tuWaitJob(t, mux, job["id"].(float64)); done["success"] != float64(1) {
		t.Fatalf("check done = %v", done)
	}
	w = tuDo(t, mux, "GET", "/title-updates/jobs", "", 200)
	if !strings.Contains(w.Body.String(), `"jobs":[`) {
		t.Fatalf("jobs = %s", w.Body.String())
	}
	w = tuDo(t, mux, "GET", fmt.Sprintf("/title-updates/jobs/%d/items", int64(job["id"].(float64))), "", 200)
	if !strings.Contains(w.Body.String(), `"itemKey":"4E4D080B"`) {
		t.Fatalf("items = %s", w.Body.String())
	}
	w = tuDo(t, mux, "GET", "/title-updates/titles/4E4D080B", "", 200)
	var title struct {
		Bases []struct {
			MediaID string `json:"mediaId"`
			Version uint32 `json:"version"`
		} `json:"bases"`
		LocalUpdates []struct {
			TUNumber      uint32 `json:"tuNumber"`
			Compatibility string `json:"compatibility"`
			LegacyCache   bool   `json:"legacyCache"`
		} `json:"localUpdates"`
		Updates []struct {
			ID            int64  `json:"id"`
			TUNumber      uint32 `json:"tuNumber"`
			Compatibility string `json:"compatibility"`
			Status        string `json:"status"`
		} `json:"updates"`
		CheckStatus string `json:"checkStatus"`
	}
	if json.Unmarshal(w.Body.Bytes(), &title) != nil || len(title.Bases) != 1 ||
		len(title.LocalUpdates) != 1 || title.LocalUpdates[0].TUNumber != 5 ||
		len(title.Updates) != 2 || title.CheckStatus != "ok" {
		t.Fatalf("title = %s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), "providerRef") || strings.Contains(w.Body.String(), "23768") {
		t.Fatalf("provider ref leaked: %s", w.Body.String())
	}
	var compatibleID, incompatibleID int64
	for _, u := range title.Updates {
		if u.Compatibility == "compatible" {
			compatibleID = u.ID
		} else {
			incompatibleID = u.ID
		}
	}
	// Gates: incompatible, batch confirmation.
	w = tuDo(t, mux, "POST", "/title-updates/download",
		fmt.Sprintf(`{"updateIds":[%d],"allowUnknown":true}`, incompatibleID), 409)
	if !strings.Contains(w.Body.String(), "incompatible_update") {
		t.Fatalf("incompatible = %s", w.Body.String())
	}
	w = tuDo(t, mux, "POST", "/title-updates/download",
		fmt.Sprintf(`{"updateIds":[%d,%d]}`, compatibleID, incompatibleID), 409)
	if !strings.Contains(w.Body.String(), "confirmation_required") {
		t.Fatalf("confirm = %s", w.Body.String())
	}
	w = tuDo(t, mux, "POST", "/title-updates/download",
		fmt.Sprintf(`{"updateIds":[%d]}`, compatibleID), 202)
	if json.Unmarshal(w.Body.Bytes(), &job) != nil || job["kind"] != "download" {
		t.Fatalf("download job = %s", w.Body.String())
	}
	if done := tuWaitJob(t, mux, job["id"].(float64)); done["success"] != float64(1) {
		t.Fatalf("download done = %v", done)
	}
	if _, err := os.Stat(filepath.Join(downloads, "title-updates", "4E4D080B", "tu00000002_00000000")); err != nil {
		t.Fatalf("staged download missing: %v", err)
	}
	w = tuDo(t, mux, "POST", fmt.Sprintf("/title-updates/updates/%d/verify", compatibleID), `{}`, 200)
	if !strings.Contains(w.Body.String(), `"verification":"verified"`) {
		t.Fatalf("verify = %s", w.Body.String())
	}
	// Job control transitions.
	tuDo(t, mux, "POST", fmt.Sprintf("/title-updates/jobs/%d/pause", int64(job["id"].(float64))), `{}`, 409)
	tuDo(t, mux, "GET", "/title-updates/jobs/424242", "", 404)

	// Imports listing and import.
	imports := filepath.Join(downloads, "imports")
	if err := os.MkdirAll(imports, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(imports, "tu00000002_00000000"), tuHeaderFixture(0xb0000, 7), 0644); err != nil {
		t.Fatal(err)
	}
	w = tuDo(t, mux, "GET", "/title-updates/imports", "", 200)
	if !strings.Contains(w.Body.String(), `"available":true`) ||
		!strings.Contains(w.Body.String(), "tu00000002_00000000") {
		t.Fatalf("imports = %s", w.Body.String())
	}
	tuDo(t, mux, "POST", "/title-updates/import", `{"filename":"../tu00000002_00000000"}`, 400)
	w = tuDo(t, mux, "POST", "/title-updates/import", `{"filename":"tu00000002_00000000"}`, 201)
	if !strings.Contains(w.Body.String(), `"provider":"local-import"`) ||
		!strings.Contains(w.Body.String(), `"tuNumber":7`) {
		t.Fatalf("import = %s", w.Body.String())
	}
}

func TestTitleUpdateRoutesRequireAuthAndCSRF(t *testing.T) {
	b := &nasBrowser{t: t, root: t.TempDir(), data: t.TempDir(), password: rand.Text()}
	if err := Setup(b.data, "operator", b.password, false); err != nil {
		t.Fatal(err)
	}
	idx, err := library.Open(b.data, b.root)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	auth, err := OpenAuth(b.data, true)
	if err != nil {
		t.Fatal(err)
	}
	b.srv, err = NewWithOptions(idx, auth, testNASOrigin,
		fstest.MapFS{"index.html": {Data: []byte("shell")}},
		Options{DownloadsDir: filepath.Join(t.TempDir(), "absent")})
	if err != nil {
		t.Fatal(err)
	}
	defer b.srv.Close()

	for _, path := range []string{
		"/api/v1/title-updates/summary", "/api/v1/title-updates/games",
		"/api/v1/title-updates/jobs", "/api/v1/title-updates/settings",
		"/api/v1/title-updates/imports",
	} {
		if w := b.request("GET", path, "", nil); w.Code != 401 {
			t.Errorf("anonymous %s: %d", path, w.Code)
		}
	}
	if w := b.request("POST", "/api/v1/title-updates/check", `{"all":true}`, nil); w.Code != 401 {
		t.Errorf("anonymous check: %d", w.Code)
	}
	b.login()
	if w := b.request("POST", "/api/v1/title-updates/settings", `{"xboxUnityTitleUpdatesEnabled":true}`,
		func(r *http.Request) { r.Header.Del("X-CSRF-Token") }); w.Code != 403 {
		t.Errorf("missing csrf: %d", w.Code)
	}
	// Downloads absent degrades gracefully; providers off by default.
	w := b.get("/api/v1/title-updates/summary", 200)
	if !strings.Contains(w.Body.String(), `"downloadsAvailable":false`) {
		t.Errorf("summary = %s", w.Body.String())
	}
	if w := b.request("POST", "/api/v1/title-updates/check", `{"all":true}`, nil); w.Code != 409 ||
		!strings.Contains(w.Body.String(), "provider_disabled") {
		t.Errorf("check without providers: %d %s", w.Code, w.Body.String())
	}
}

func TestTitleUpdatePlanEndpointsAndAutoSetting(t *testing.T) {
	_, mux, _ := tuFixture(t)

	// Check first (auto-download off by default).
	w := tuDo(t, mux, "POST", "/title-updates/titles/4E4D080B/check", `{}`, 202)
	var job map[string]any
	if json.Unmarshal(w.Body.Bytes(), &job) != nil {
		t.Fatal(w.Body.String())
	}
	done := tuWaitJob(t, mux, job["id"].(float64))
	if done["percent"] != float64(100) || done["etaSeconds"] != float64(0) ||
		done["unknownSizeItems"] != float64(0) {
		t.Fatalf("job aggregates = %v", done)
	}
	w = tuDo(t, mux, "GET", fmt.Sprintf("/title-updates/jobs/%d/items", int64(job["id"].(float64))), "", 200)
	for _, key := range []string{`"name":`, `"tuNumber":`, `"provider":`, `"filename":`, `"errorMessage":""`} {
		if !strings.Contains(w.Body.String(), key) {
			t.Fatalf("item missing %s: %s", key, w.Body.String())
		}
	}

	// The fixture's compatible TU18 shares its ContentID with the
	// local catalog TU, so the plan skips it as already local; the
	// other candidate is incompatible. Nothing is selected.
	w = tuDo(t, mux, "POST", "/title-updates/download-plan",
		`{"mode":"latest-compatible","scope":"selected","titleIds":["4E4D080B"]}`, 200)
	var plan struct {
		PlanHash    string `json:"planHash"`
		UpdateCount int    `json:"updateCount"`
		Destination string `json:"destination"`
		Skipped     struct {
			AlreadyLocal int `json:"alreadyLocal"`
			Incompatible int `json:"incompatible"`
			NoCompatible int `json:"noCompatible"`
		} `json:"skipped"`
		Games []any `json:"games"`
	}
	if json.Unmarshal(w.Body.Bytes(), &plan) != nil || plan.UpdateCount != 0 ||
		plan.Destination != "/downloads/title-updates" || len(plan.PlanHash) != 64 ||
		plan.Skipped.AlreadyLocal != 1 || plan.Skipped.Incompatible != 1 ||
		plan.Skipped.NoCompatible != 1 || plan.Games == nil {
		t.Fatalf("plan = %s", w.Body.String())
	}
	tuDo(t, mux, "POST", "/title-updates/download-plan",
		`{"mode":"bogus","scope":"all"}`, 400)
	w = tuDo(t, mux, "POST", "/title-updates/download-plan/confirm",
		`{"mode":"latest-compatible","scope":"selected","titleIds":["4E4D080B"],"planHash":"`+
			strings.Repeat("0", 64)+`"}`, 409)
	if !strings.Contains(w.Body.String(), "plan_changed") {
		t.Fatalf("confirm mismatch = %s", w.Body.String())
	}
	w = tuDo(t, mux, "POST", "/title-updates/download-plan/confirm",
		`{"mode":"latest-compatible","scope":"selected","titleIds":["4E4D080B"],"planHash":"`+
			plan.PlanHash+`"}`, 409)
	if !strings.Contains(w.Body.String(), "nothing_to_download") {
		t.Fatalf("confirm empty = %s", w.Body.String())
	}
	w = tuDo(t, mux, "POST", "/title-updates/retry-failed-downloads", `{}`, 409)
	if !strings.Contains(w.Body.String(), "nothing_to_download") {
		t.Fatalf("retry failed = %s", w.Body.String())
	}

	// autoDownloadCompatible round-trips and partial updates keep it.
	w = tuDo(t, mux, "GET", "/title-updates/settings", "", 200)
	if !strings.Contains(w.Body.String(), `"autoDownloadCompatible":false`) {
		t.Fatalf("settings default = %s", w.Body.String())
	}
	w = tuDo(t, mux, "POST", "/title-updates/settings", `{"autoDownloadCompatible":true}`, 200)
	if !strings.Contains(w.Body.String(), `"autoDownloadCompatible":true`) {
		t.Fatalf("settings auto on = %s", w.Body.String())
	}
	w = tuDo(t, mux, "POST", "/title-updates/settings", `{}`, 200)
	if !strings.Contains(w.Body.String(), `"autoDownloadCompatible":true`) {
		t.Fatalf("settings partial kept auto = %s", w.Body.String())
	}
	w = tuDo(t, mux, "POST", "/title-updates/settings", `{"autoDownloadCompatible":false}`, 200)
	if !strings.Contains(w.Body.String(), `"autoDownloadCompatible":false`) {
		t.Fatalf("settings auto off = %s", w.Body.String())
	}
}
