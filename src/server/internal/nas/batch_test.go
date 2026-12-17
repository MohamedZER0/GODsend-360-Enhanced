package nas

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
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

type nasMockProvider struct{ art []byte }

func (m nasMockProvider) Name() string { return "mock" }
func (m nasMockProvider) Lookup(ctx context.Context, titleID, name string) (library.BatchLookup, error) {
	return library.BatchLookup{
		CanonicalTitle: "Canonical " + titleID, ProviderRef: titleID,
		Artwork: []library.BatchArtworkCandidate{{Kind: "cover", URL: "mock://cover", ProviderRef: titleID}},
	}, nil
}
func (m nasMockProvider) FetchArtwork(ctx context.Context, c library.BatchArtworkCandidate) ([]byte, error) {
	return m.art, nil
}

func batchPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			img.Set(x, y, color.RGBA{40, 120, 200, 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// batchFixtureLibrary builds a scanned catalog with one GOD title (two
// discs) and one XBLA title, plus a batch engine backed by a mock provider.
func batchFixtureLibrary(t *testing.T, providers []library.BatchProvider) (*library.Index, http.Handler) {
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
	header := func(content, title uint32, disc byte, name string) []byte {
		h := phase5aHeader(content, disc, name)
		binary.BigEndian.PutUint32(h[0x360:], title)
		return h
	}
	for disc := byte(1); disc <= 2; disc++ {
		name := "Example Game (USA) (Disc " + string(rune('0'+disc)) + ")"
		write("game/disc"+string(rune('0'+disc)), header(0x7000, 0x4e4d080b, disc, name))
		write("game/disc"+string(rune('0'+disc))+".data/Data0000", []byte("segment"))
	}
	write("arcade/game", header(0xd0000, 0x5841080b, 1, "Arcade Game"))
	idx, err := library.Open(t.TempDir(), root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { idx.Close() })
	if _, err := idx.Scan(t.Context(), library.Options{}); err != nil {
		t.Fatal(err)
	}
	settings := library.DefaultBatchSettings()
	settings.MinRequestIntervalMS = 0
	if err := idx.SetBatchSettings(t.Context(), settings); err != nil {
		t.Fatal(err)
	}
	engine, err := library.NewBatchEngine(idx, func(ctx context.Context) ([]library.BatchProvider, error) {
		return providers, nil
	}, library.BatchEngineOptions{BackoffBase: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)
	mux := http.NewServeMux()
	registerCatalog(mux, idx)
	registerBatch(mux, idx, engine)
	return idx, mux
}

func batchDo(t *testing.T, mux http.Handler, method, path, body string, status int) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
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

func TestBatchEndpointsAndCollectionFilter(t *testing.T) {
	_, mux := batchFixtureLibrary(t, []library.BatchProvider{nasMockProvider{batchPNG(t)}})

	// Collection filtering in Games mode: GOD excludes the XBLA title.
	for path, want := range map[string]int{
		"/library/games":                               2,
		"/library/games?collection=all":                2,
		"/library/games?collection=GOD":                1,
		"/library/games?collection=xbla":               1,
		"/library/games?collection=ISO":                0,
		"/library/games?kind=god":                      1,
		"/library/games?collection=god&search=arcade":  0,
		"/library/games?collection=xbla&search=arcade": 1,
	} {
		w := batchDo(t, mux, "GET", path, "", 200)
		var page struct {
			Items []groupDTO `json:"items"`
			Total int        `json:"total"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || page.Total != want {
			t.Fatalf("%s total = %d, want %d (%s)", path, page.Total, want, w.Body.String())
		}
		if want == 1 && strings.Contains(path, "god") && page.Items[0].TitleID != "4E4D080B" {
			t.Fatalf("%s wrong title %+v", path, page.Items[0])
		}
	}
	batchDo(t, mux, "GET", "/library/games?collection=dlc", "", 400)
	batchDo(t, mux, "GET", "/library/games?collection=god&kind=xbla", "", 400)

	// Settings: defaults, partial update, validation.
	w := batchDo(t, mux, "GET", "/library/metadata-settings", "", 200)
	var settings batchSettingsDTO
	if err := json.Unmarshal(w.Body.Bytes(), &settings); err != nil {
		t.Fatal(err)
	}
	if settings.AutoRetrieveMissing || settings.Concurrency != 2 ||
		strings.Join(settings.ProviderPriority, ",") != "xboxunity,romm,xbox-cdn" {
		t.Fatalf("default settings: %+v", settings)
	}
	w = batchDo(t, mux, "POST", "/library/metadata-settings",
		`{"providerPriority":["romm","xbox-cdn"],"autoRetrieveMissing":true,"concurrency":3}`, 200)
	if err := json.Unmarshal(w.Body.Bytes(), &settings); err != nil {
		t.Fatal(err)
	}
	if !settings.AutoRetrieveMissing || settings.Concurrency != 3 ||
		strings.Join(settings.ProviderPriority, ",") != "romm,xbox-cdn,xboxunity" {
		t.Fatalf("updated settings: %+v", settings)
	}
	batchDo(t, mux, "POST", "/library/metadata-settings", `{"providerPriority":["nope"]}`, 400)
	batchDo(t, mux, "POST", "/library/metadata-settings", `{"concurrency":99}`, 400)
	batchDo(t, mux, "POST", "/library/metadata-settings", `{"bogus":1}`, 400)

	// Job lifecycle through the API.
	w = batchDo(t, mux, "POST", "/library/metadata-jobs", `{"mode":"all"}`, 202)
	var job batchJobDTO
	if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	if job.Total != 2 || job.Mode != "all" || job.Trigger != "manual" {
		t.Fatalf("created job: %+v", job)
	}
	deadline := time.Now().Add(10 * time.Second)
	for job.Status != "completed" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		w = batchDo(t, mux, "GET", "/library/metadata-jobs/1", "", 200)
		if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil {
			t.Fatal(err)
		}
	}
	if job.Status != "completed" || job.Success != 2 || job.Done != 2 || job.Remaining != 0 {
		t.Fatalf("finished job: %+v", job)
	}
	w = batchDo(t, mux, "GET", "/library/metadata-jobs", "", 200)
	if !strings.Contains(w.Body.String(), `"id":1`) {
		t.Fatalf("job list: %s", w.Body.String())
	}
	w = batchDo(t, mux, "GET", "/library/metadata-jobs/1/items?status=success", "", 200)
	var items struct {
		Items []batchItemDTO `json:"items"`
		Total int            `json:"total"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &items); err != nil || items.Total != 2 {
		t.Fatalf("items: %s %v", w.Body.String(), err)
	}
	for _, item := range items.Items {
		if !item.MetadataOK || !item.ArtworkOK || item.ArtworkStored != 1 || item.Provider != "mock" {
			t.Fatalf("item outcome: %+v", item)
		}
	}
	batchDo(t, mux, "GET", "/library/metadata-jobs/1/items?status=bogus", "", 400)
	batchDo(t, mux, "GET", "/library/metadata-jobs/99", "", 404)
	// Terminal job rejects transitions.
	batchDo(t, mux, "POST", "/library/metadata-jobs/1/pause", `{}`, 409)
	batchDo(t, mux, "POST", "/library/metadata-jobs/1/cancel", `{}`, 409)
	batchDo(t, mux, "POST", "/library/metadata-jobs/1/retry-failed", `{}`, 409)
	// Validation.
	batchDo(t, mux, "POST", "/library/metadata-jobs", `{"mode":"bogus"}`, 400)
	batchDo(t, mux, "POST", "/library/metadata-jobs", `{"mode":"selected"}`, 400)
	batchDo(t, mux, "POST", "/library/metadata-jobs",
		`{"mode":"selected","titleIds":["DEADBEEF"]}`, 404)
	batchDo(t, mux, "POST", "/library/metadata-jobs",
		`{"mode":"all","titleIds":["4E4D080B"]}`, 400)
}

func TestBatchNoProvidersConflict(t *testing.T) {
	_, mux := batchFixtureLibrary(t, nil)
	w := batchDo(t, mux, "POST", "/library/metadata-jobs", `{"mode":"missing-covers"}`, 409)
	if !strings.Contains(w.Body.String(), "provider_disabled") {
		t.Fatalf("no-provider response: %s", w.Body.String())
	}
}

func TestResolveBatchProvidersPriority(t *testing.T) {
	idx, _ := batchFixtureLibrary(t, nil)
	for _, name := range []string{"xboxunity", "romm", "xbox-cdn"} {
		cfg := library.ProviderConfig{Name: name, Enabled: true}
		if name == "romm" {
			cfg.BaseURL = "http://127.0.0.1:9"
		}
		if err := idx.SetProviderConfig(t.Context(), cfg); err != nil {
			t.Fatal(err)
		}
	}
	settings, _ := idx.BatchSettings(t.Context())
	settings.ProviderPriority = []string{"romm", "xboxunity"}
	if err := idx.SetBatchSettings(t.Context(), settings); err != nil {
		t.Fatal(err)
	}
	providers, err := resolveBatchProviders(idx)(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, p := range providers {
		names = append(names, p.Name())
	}
	if strings.Join(names, ",") != "romm,xboxunity,xbox-cdn" {
		t.Fatalf("provider order: %v", names)
	}
	// Disabled providers drop out entirely.
	if err := idx.SetProviderConfig(t.Context(), library.ProviderConfig{Name: "romm"}); err != nil {
		t.Fatal(err)
	}
	providers, _ = resolveBatchProviders(idx)(t.Context())
	if len(providers) != 2 || providers[0].Name() != "xboxunity" {
		t.Fatalf("disabled provider kept: %v", providers)
	}
}

func TestBatchRoutesRequireAuthAndCSRF(t *testing.T) {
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
	b.srv, err = New(idx, auth, testNASOrigin, fstest.MapFS{"index.html": {Data: []byte("shell")}})
	if err != nil {
		t.Fatal(err)
	}
	defer b.srv.Close()

	for _, path := range []string{
		"/api/v1/library/metadata-jobs", "/api/v1/library/metadata-settings",
		"/api/v1/library/games?collection=god",
	} {
		if w := b.request("GET", path, "", nil); w.Code != 401 {
			t.Errorf("anonymous %s: %d", path, w.Code)
		}
	}
	if w := b.request("POST", "/api/v1/library/metadata-jobs", `{"mode":"all"}`, nil); w.Code != 401 {
		t.Errorf("anonymous job create: %d", w.Code)
	}
	b.login()
	// CSRF is required for mutations.
	if w := b.request("POST", "/api/v1/library/metadata-settings", `{"concurrency":2}`,
		func(r *http.Request) { r.Header.Del("X-CSRF-Token") }); w.Code != 403 {
		t.Errorf("missing csrf: %d", w.Code)
	}
	if w := b.request("POST", "/api/v1/library/metadata-jobs", `{"mode":"all"}`,
		func(r *http.Request) { r.Header.Set("X-CSRF-Token", "invalid") }); w.Code != 403 {
		t.Errorf("invalid csrf: %d", w.Code)
	}
	b.get("/api/v1/library/metadata-jobs", 200)
	b.get("/api/v1/library/metadata-settings", 200)
	if w := b.request("POST", "/api/v1/library/metadata-settings", `{"concurrency":2}`, nil); w.Code != 200 {
		t.Errorf("authenticated settings update: %d %s", w.Code, w.Body.String())
	}
	// No providers enabled by default: job creation conflicts, contacts nobody.
	if w := b.request("POST", "/api/v1/library/metadata-jobs", `{"mode":"all"}`, nil); w.Code != 409 {
		t.Errorf("job without providers: %d %s", w.Code, w.Body.String())
	}
}
