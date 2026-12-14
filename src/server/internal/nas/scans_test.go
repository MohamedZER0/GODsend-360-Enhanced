package nas

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"godsend/services/library"
)

// Test projections at the handler boundary. Server tests separately exercise
// authentication, CSRF and origin checks surrounding this mux.
func TestJobHistoryProjection(t *testing.T) {
	root := t.TempDir()
	private := filepath.Join(root, "00000001")
	if err := os.Mkdir(private, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(private, "secret"), []byte("save"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "visible.iso"), []byte("disc"), 0600); err != nil {
		t.Fatal(err)
	}
	x, err := library.Open(t.TempDir(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer x.Close()
	j, err := newJobs(x)
	if err != nil {
		t.Fatal(err)
	}
	defer j.close()
	mux := http.NewServeMux()
	j.register(mux)
	request := func(method, suffix, body string, want int) string {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, "/api/v1/scans"+suffix, strings.NewReader(body)))
		result := w.Body.String()
		if w.Code != want || strings.Contains(result, root) || strings.Contains(result, "secret") || strings.Contains(result, "visible.iso") {
			t.Fatalf("unexpected job response: %d %s", w.Code, result)
		}
		return result
	}
	request("POST", "", "{}", 400)
	request("POST", "", "{\"full\":true}", 202)
	// Join without relying on scheduler timing or triggering cancellation.
	var item jobDTO
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if err := json.Unmarshal([]byte(request("GET", "/1", "", 200)), &item); err != nil {
			t.Fatal(err)
		}
		if item.Status != "running" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if item.Status != "completed" || item.Seen != 1 || !item.Full {
		t.Fatal(item)
	}
	request("GET", "/2", "", 404)
	request("GET", "/-1", "", 400)
	request("POST", "/2/cancel", "{}", 409)
	if history := request("GET", "", "", 200); !strings.Contains(history, "\"seen\":1") {
		t.Fatal(history)
	}
}
