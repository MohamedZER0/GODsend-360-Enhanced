package nas

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"godsend/services/library"
)

// conversionISO builds a minimal synthetic XDVDFS disc image with a
// synthetic XEX2 executable (title 4E4D080B, media 0ABC1234), mirroring
// the conversion core fixture layout.
func conversionISO() []byte {
	const sector = 2048
	img := make([]byte, 0x30*sector)
	desc := img[0x20*sector:]
	copy(desc, "MICROSOFT*XBOX*MEDIA")
	binary.LittleEndian.PutUint32(desc[20:], 0x21)
	binary.LittleEndian.PutUint32(desc[24:], sector)
	copy(desc[sector-20:], "MICROSOFT*XBOX*MEDIA")
	xex := make([]byte, 512)
	copy(xex, "XEX2")
	binary.BigEndian.PutUint32(xex[20:], 1)
	binary.BigEndian.PutUint32(xex[24:], 0x40006)
	binary.BigEndian.PutUint32(xex[28:], 32)
	binary.BigEndian.PutUint32(xex[32:], 0x0abc1234)
	binary.BigEndian.PutUint32(xex[36:], 3)
	binary.BigEndian.PutUint32(xex[40:], 1)
	binary.BigEndian.PutUint32(xex[44:], 0x4e4d080b)
	xex[50], xex[51] = 1, 1
	for i := 64; i < len(xex); i++ {
		xex[i] = byte(i)
	}
	data := make([]byte, 5000)
	for i := range data {
		data[i] = byte(i * 7)
	}
	type entry struct {
		name   string
		sector uint32
		size   uint32
		dir    bool
	}
	table := func(entries []entry) []byte {
		buf := make([]byte, sector)
		for i := range buf {
			buf[i] = 0xff
		}
		pos := 0
		for _, e := range entries {
			binary.LittleEndian.PutUint16(buf[pos:], 0)
			binary.LittleEndian.PutUint16(buf[pos+2:], 0)
			binary.LittleEndian.PutUint32(buf[pos+4:], e.sector)
			binary.LittleEndian.PutUint32(buf[pos+8:], e.size)
			buf[pos+12] = 0
			if e.dir {
				buf[pos+12] = 0x10
			}
			buf[pos+13] = byte(len(e.name))
			copy(buf[pos+14:], e.name)
			pos = (pos + 14 + len(e.name) + 3) &^ 3
		}
		return buf
	}
	inner := []byte("hello from the subdir\n")
	copy(img[0x21*sector:], table([]entry{
		{"empty.dat", 0x28, 0, false},
		{"default.xex", 0x22, uint32(len(xex)), false},
		{"data.bin", 0x23, uint32(len(data)), false},
		{"sub", 0x26, sector, true},
	}))
	copy(img[0x22*sector:], xex)
	copy(img[0x23*sector:], data)
	copy(img[0x26*sector:], table([]entry{
		{"inner.txt", 0x27, uint32(len(inner)), false},
		{"zero.bin", 0x28, 0, false},
	}))
	copy(img[0x27*sector:], inner)
	return img
}

func conversionFixture(t *testing.T) (http.Handler, string, string) {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "disc.iso"), conversionISO(), 0444); err != nil {
		t.Fatal(err)
	}
	idx, err := library.Open(t.TempDir(), root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { idx.Close() })
	if _, err := idx.Scan(t.Context(), library.Options{}); err != nil {
		t.Fatal(err)
	}
	workspace, output, downloads := t.TempDir(), t.TempDir(), t.TempDir()
	engine, err := library.NewConversionEngine(idx, resolveCompressatorium(idx),
		library.ConversionEngineOptions{
			WorkspaceDir: workspace, OutputDir: output, DownloadsDir: downloads,
		})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)
	mux := http.NewServeMux()
	registerConversion(mux, idx, engine)
	return mux, output, downloads
}

func conversionJSON(t *testing.T, mux http.Handler, method, path, body string, status int) map[string]any {
	t.Helper()
	w := batchDo(t, mux, method, path, body, status)
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s %s: %v (%s)", method, path, err, w.Body.String())
	}
	return out
}

func TestConversionEndpoints(t *testing.T) {
	mux, output, _ := conversionFixture(t)

	summary := conversionJSON(t, mux, "GET", "/conversion/summary", "", 200)
	if summary["workspaceAvailable"] != true || summary["outputAvailable"] != true ||
		summary["downloadsAvailable"] != true {
		t.Fatalf("summary availability: %v", summary)
	}
	routes, _ := summary["routes"].([]any)
	if len(routes) != 8 {
		t.Fatalf("routes: %v", routes)
	}
	zar := routes[7].(map[string]any)
	if zar["id"] != "iso-to-zar" || zar["available"] != false || zar["reason"] == "" {
		t.Fatalf("zar route: %v", zar)
	}
	compressatorium := summary["compressatorium"].(map[string]any)
	if compressatorium["configured"] != false || compressatorium["hasToken"] != false {
		t.Fatalf("compressatorium summary: %v", compressatorium)
	}

	sources := conversionJSON(t, mux, "GET", "/conversion/sources?format=iso", "", 200)["sources"].([]any)
	if len(sources) != 1 {
		t.Fatalf("sources: %v", sources)
	}
	source := sources[0].(map[string]any)
	if source["titleId"] != "4E4D080B" || source["mediaId"] != "0ABC1234" ||
		source["kind"] != "iso" || source["format"] != "iso-original" {
		t.Fatalf("source: %v", source)
	}
	packageID := int64(source["packageId"].(float64))

	plan := conversionJSON(t, mux, "POST", "/conversion/plan",
		fmt.Sprintf(`{"packageIds":[%d],"route":"iso-to-god"}`, packageID), 200)
	items := plan["items"].([]any)
	if len(items) != 1 || plan["destination"] != "/output" {
		t.Fatalf("plan: %v", plan)
	}
	planItem := items[0].(map[string]any)
	if planItem["outputName"] != "4E4D080B/00007000/0ABC1234" || planItem["conflict"] != "" {
		t.Fatalf("plan item: %v", planItem)
	}
	conversionJSON(t, mux, "POST", "/conversion/plan",
		fmt.Sprintf(`{"packageIds":[%d],"route":"bogus"}`, packageID), 400)
	conversionJSON(t, mux, "POST", "/conversion/plan",
		fmt.Sprintf(`{"packageIds":[%d],"route":"iso-to-zar"}`, packageID), 409)

	job := conversionJSON(t, mux, "POST", "/conversion/jobs",
		fmt.Sprintf(`{"packageIds":[%d],"route":"iso-to-god","verify":true}`, packageID), 202)
	jobID := int64(job["id"].(float64))
	if job["kind"] != "conversion" || job["route"] != "iso-to-god" {
		t.Fatalf("job: %v", job)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		job = conversionJSON(t, mux, "GET", fmt.Sprintf("/conversion/jobs/%d", jobID), "", 200)
		if job["status"] == "completed" || job["status"] == "failed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job stuck: %v", job)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if job["status"] != "completed" || job["completed"] != float64(1) || job["percent"] != float64(100) {
		t.Fatalf("finished job: %v", job)
	}
	jobItems := conversionJSON(t, mux, "GET", fmt.Sprintf("/conversion/jobs/%d/items", jobID), "", 200)["items"].([]any)
	if len(jobItems) != 1 || jobItems[0].(map[string]any)["status"] != "completed" ||
		jobItems[0].(map[string]any)["sha256"] == "" {
		t.Fatalf("job items: %v", jobItems)
	}
	if _, err := os.Stat(filepath.Join(output, "4E4D080B", "00007000", "0ABC1234")); err != nil {
		t.Fatalf("output missing: %v", err)
	}
	outputs := conversionJSON(t, mux, "GET", "/conversion/outputs", "", 200)["outputs"].([]any)
	if len(outputs) != 1 || outputs[0].(map[string]any)["format"] != "god" {
		t.Fatalf("outputs: %v", outputs)
	}
	title := conversionJSON(t, mux, "GET", "/conversion/titles/4E4D080B", "", 200)
	if len(title["sources"].([]any)) != 1 || len(title["previousResults"].([]any)) != 1 {
		t.Fatalf("title: %v", title)
	}
	jobs := conversionJSON(t, mux, "GET", "/conversion/jobs", "", 200)["jobs"].([]any)
	if len(jobs) != 1 {
		t.Fatalf("jobs: %v", jobs)
	}
	// Invalid transitions and unknown jobs use stable codes.
	w := batchDo(t, mux, "POST", fmt.Sprintf("/conversion/jobs/%d/pause", jobID), `{}`, 409)
	if !strings.Contains(w.Body.String(), "invalid_transition") {
		t.Fatalf("pause completed job: %s", w.Body.String())
	}
	batchDo(t, mux, "GET", "/conversion/jobs/9999", "", 404)
}

func TestConversionSettingsAndImportEndpoints(t *testing.T) {
	mux, _, downloads := conversionFixture(t)

	saved := conversionJSON(t, mux, "POST", "/conversion/settings", `{
		"concurrency":2,"cpuLimit":1.5,"memoryLimitMB":512,"autoVerify":true,
		"compressatoriumEnabled":true,
		"compressatoriumBaseUrl":"http://compressatorium.local:8080",
		"compressatoriumToken":"s3cret-token",
		"compressatoriumPathMappings":[{"local":"/workspace","remote":"/shared/workspace"}]
	}`, 200)
	raw, _ := json.Marshal(saved)
	if strings.Contains(string(raw), "s3cret-token") {
		t.Fatal("token leaked in settings response")
	}
	compressatorium := saved["compressatorium"].(map[string]any)
	if compressatorium["hasToken"] != true || compressatorium["configured"] != true ||
		len(compressatorium["pathMappings"].([]any)) != 1 {
		t.Fatalf("saved compressatorium: %v", compressatorium)
	}
	summary := conversionJSON(t, mux, "GET", "/conversion/summary", "", 200)
	raw, _ = json.Marshal(summary)
	if strings.Contains(string(raw), "s3cret-token") {
		t.Fatal("token leaked in summary")
	}
	// Library path mapping is rejected.
	w := batchDo(t, mux, "POST", "/conversion/settings",
		`{"compressatoriumPathMappings":[{"local":"/library","remote":"/shared"}]}`, 400)
	if !strings.Contains(w.Body.String(), "invalid_settings") {
		t.Fatalf("library mapping: %s", w.Body.String())
	}
	// Test endpoint reports failure without a reachable service, with
	// a sanitized error and no token.
	test := conversionJSON(t, mux, "POST", "/conversion/compressatorium/test", `{}`, 200)
	if test["ok"] != false || test["error"] == "" || test["error"] == nil {
		t.Fatalf("test result: %v", test)
	}
	raw, _ = json.Marshal(test)
	if strings.Contains(string(raw), "s3cret") {
		t.Fatal("token leaked in test result")
	}

	// Imports: list, import, invalid names.
	importsDir := filepath.Join(downloads, "imports")
	if err := os.MkdirAll(importsDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(importsDir, "original.iso"), conversionISO(), 0644); err != nil {
		t.Fatal(err)
	}
	imports := conversionJSON(t, mux, "GET", "/conversion/imports", "", 200)["imports"].([]any)
	if len(imports) != 1 || imports[0].(map[string]any)["detectedFormat"] != "iso-original" ||
		imports[0].(map[string]any)["titleId"] != "4E4D080B" {
		t.Fatalf("imports: %v", imports)
	}
	imported := conversionJSON(t, mux, "POST", "/conversion/import", `{"name":"original.iso"}`, 201)
	if imported["format"] != "iso-original" || imported["name"] != "originals/original.iso" {
		t.Fatalf("imported: %v", imported)
	}
	w = batchDo(t, mux, "POST", "/conversion/import", `{"name":"../original.iso"}`, 400)
	if !strings.Contains(w.Body.String(), "invalid_import") {
		t.Fatalf("traversal import: %s", w.Body.String())
	}
	batchDo(t, mux, "POST", "/conversion/import", `{"name":"missing.iso"}`, 404)
}
