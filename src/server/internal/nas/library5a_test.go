package nas

import (
	"bytes"
	"encoding/base64"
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
	"unicode/utf16"

	"godsend/services/library"
)

func phase5aHeader(content uint32, disc byte, name string) []byte {
	h := make([]byte, 0xa000)
	copy(h, "LIVE")
	binary.BigEndian.PutUint32(h[0x340:], uint32(len(h)))
	binary.BigEndian.PutUint32(h[0x344:], content)
	binary.BigEndian.PutUint32(h[0x348:], 2)
	binary.BigEndian.PutUint32(h[0x354:], 0x0abc1234+uint32(disc))
	binary.BigEndian.PutUint32(h[0x360:], 0x4e4d080b)
	h[0x366], h[0x367] = disc, 2
	h[0x379] = 0x24
	if content == 0x7000 {
		binary.BigEndian.PutUint32(h[0x3a9:], 1)
	}
	for i, u := range utf16.Encode([]rune(name)) {
		binary.BigEndian.PutUint16(h[0x411+i*2:], u)
	}
	return h
}

func TestLibrary5ARoutes(t *testing.T) {
	root := t.TempDir()
	write := func(path string, data []byte) {
		t.Helper()
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, 0444); err != nil {
			t.Fatal(err)
		}
	}
	for disc := byte(1); disc <= 2; disc++ {
		name := "Example Game (USA) (Disc " + string(rune('0'+disc)) + ")"
		write("game/disc"+string(rune('0'+disc)), phase5aHeader(0x7000, disc, name))
		write("game/disc"+string(rune('0'+disc))+".data/Data0000", []byte("segment"))
	}
	write("extras/dlc", phase5aHeader(2, 1, "Example DLC"))
	idx, err := library.Open(t.TempDir(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err := idx.Scan(t.Context(), library.Options{}); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	registerCatalog(mux, idx)
	do := func(method, path, body string, status int) *httptest.ResponseRecorder {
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
		if strings.Contains(w.Body.String(), "s3cret-value") {
			t.Fatalf("%s leaked provider secret", path)
		}
		return w
	}

	// Grouped games: one card, two discs, one DLC.
	w := do("GET", "/library/games", "", 200)
	var groups struct {
		Items []groupDTO `json:"items"`
		Total int        `json:"total"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &groups); err != nil {
		t.Fatal(err)
	}
	if groups.Total != 1 || len(groups.Items) != 1 || groups.Items[0].DiscCount != 2 ||
		groups.Items[0].DLCCount != 1 || groups.Items[0].Name != "Example Game" ||
		groups.Items[0].OriginalName != "Example Game (USA) (Disc 1)" {
		t.Fatalf("groups: %+v", groups)
	}
	// Statistics distinguish playable titles from physical packages.
	w = do("GET", "/library/statistics", "", 200)
	var stats statsDTO
	if err := json.Unmarshal(w.Body.Bytes(), &stats); err != nil {
		t.Fatal(err)
	}
	if stats.Packages != 3 || stats.PlayableTitles != 1 || stats.Editions != 1 {
		t.Fatalf("stats: %+v", stats)
	}
	// Metadata correction overlay.
	do("POST", "/library/titles/4E4D080B/metadata", `{"userTitle":"My Example"}`, 200)
	w = do("GET", "/library/games/4E4D080B", "", 200)
	var game gameDTO
	if err := json.Unmarshal(w.Body.Bytes(), &game); err != nil {
		t.Fatal(err)
	}
	if game.Name != "My Example" || game.UserTitle != "My Example" ||
		game.OriginalName != "Example Game (USA) (Disc 1)" || len(game.Editions) != 1 {
		t.Fatalf("game: %+v", game)
	}
	do("POST", "/library/titles/DEADBEEF/metadata", `{"userTitle":"Nope"}`, 404)

	// Providers disabled by default; refresh refuses without contacting anyone.
	w = do("GET", "/providers", "", 200)
	if !strings.Contains(w.Body.String(), `"enabled":false`) {
		t.Fatalf("providers not disabled by default: %s", w.Body.String())
	}
	do("POST", "/library/titles/4E4D080B/artwork/refresh", `{}`, 409)
	// RomM secret is stored but never returned.
	w = do("POST", "/providers/romm",
		`{"enabled":true,"baseUrl":"http://127.0.0.1:9","username":"operator","secret":"s3cret-value"}`, 200)
	if !strings.Contains(w.Body.String(), `"hasSecret":true`) {
		t.Fatalf("provider save: %s", w.Body.String())
	}
	do("GET", "/providers", "", 200)
	// Fixed-host providers cannot be repointed.
	do("POST", "/providers/xboxunity", `{"enabled":true,"baseUrl":"https://evil.example"}`, 400)
	do("POST", "/providers/romm", `{"enabled":false,"baseUrl":"","username":"","clearSecret":true}`, 200)
	// Legacy HTTP artwork opt-in: off by default, Xbox CDN only, persisted.
	w = do("GET", "/providers", "", 200)
	if strings.Contains(w.Body.String(), `"allowLegacyHttpArtwork":true`) {
		t.Fatalf("legacy HTTP artwork on by default: %s", w.Body.String())
	}
	w = do("POST", "/providers/xbox-cdn", `{"enabled":true,"allowLegacyHttpArtwork":true}`, 200)
	if !strings.Contains(w.Body.String(), `"allowLegacyHttpArtwork":true`) {
		t.Fatalf("legacy HTTP opt-in not saved: %s", w.Body.String())
	}
	w = do("POST", "/providers/romm", `{"enabled":false,"allowLegacyHttpArtwork":true}`, 200)
	if strings.Contains(w.Body.String(), `"allowLegacyHttpArtwork":true`) {
		t.Fatalf("legacy HTTP opt-in leaked to romm: %s", w.Body.String())
	}
	w = do("GET", "/providers", "", 200)
	if !strings.Contains(w.Body.String(), `"allowLegacyHttpArtwork":true`) {
		t.Fatalf("legacy HTTP opt-in not persisted: %s", w.Body.String())
	}
	do("POST", "/providers/xbox-cdn", `{"enabled":false,"allowLegacyHttpArtwork":false}`, 200)

	// Local artwork import, selection and serving.
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			img.Set(x, y, color.RGBA{200, 40, 40, 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]string{
		"kind": "cover", "dataBase64": base64.StdEncoding.EncodeToString(buf.Bytes()),
	})
	w = do("POST", "/library/titles/4E4D080B/artwork/import", string(payload), 200)
	var imported struct {
		Artwork []artworkDTO `json:"artwork"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &imported); err != nil || len(imported.Artwork) != 1 ||
		!imported.Artwork[0].Selected {
		t.Fatalf("import: %s %v", w.Body.String(), err)
	}
	w = do("GET", strings.TrimPrefix(imported.Artwork[0].URL, "/api/v1"), "", 200)
	if w.Header().Get("Content-Type") != "image/png" || w.Body.Len() == 0 {
		t.Fatalf("artwork serve: %s %d bytes", w.Header().Get("Content-Type"), w.Body.Len())
	}
	// SVG import is rejected as active content.
	svg, _ := json.Marshal(map[string]string{
		"kind": "cover",
		"dataBase64": base64.StdEncoding.EncodeToString(
			[]byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)),
	})
	do("POST", "/library/titles/4E4D080B/artwork/import", string(svg), 400)
	do("POST", "/library/titles/4E4D080B/artwork/invalidate", `{"kind":"cover"}`, 200)
	do("GET", strings.TrimPrefix(imported.Artwork[0].URL, "/api/v1"), "", 404)
}
