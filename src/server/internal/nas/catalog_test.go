package nas

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"godsend/services/library"
)

func TestCatalogRoutes(t *testing.T) {
	root := t.TempDir()
	for name, kind := range map[string]uint32{"secret-file": 2, "secret-profile": 1} {
		b := make([]byte, 0xa000)
		copy(b, "LIVE")
		binary.BigEndian.PutUint32(b[0x340:], uint32(len(b)))
		binary.BigEndian.PutUint32(b[0x344:], kind)
		binary.BigEndian.PutUint32(b[0x348:], 2)
		b[0x379] = 0x24
		binary.BigEndian.PutUint32(b[0x360:], 0x1234abcd)
		for j, r := range "<script>alert(1)</script>" {
			binary.BigEndian.PutUint16(b[0x411+2*j:], uint16(r))
		}
		if err := os.WriteFile(filepath.Join(root, name), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	idx, err := library.Open(t.TempDir(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err = idx.Scan(t.Context(), library.Options{}); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	registerCatalog(mux, idx)
	get := func(path string, status int, out any) {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/library"+path, nil))
		body := w.Body.String()
		if w.Code != status {
			t.Fatalf("%s: %d %s", path, w.Code, body)
		}
		for _, bad := range []string{"secret-", root, "<script>", "path", "identity", "headerDigest", "fingerprint", "sensitive"} {
			if strings.Contains(strings.ToLower(body), strings.ToLower(bad)) {
				t.Errorf("%s leaked %s: %s", path, bad, body)
			}
		}
		if out != nil {
			if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
	}
	var p pageDTO
	get("?titleId=1234abcd&search=alert&kind=dlc&limit=1&sort=id", 200, &p)
	if p.Total != 1 || len(p.Items) != 1 || p.Items[0].Name != "<script>alert(1)</script>" {
		t.Fatalf("page: %+v", p)
	}
	get(fmt.Sprintf("/packages/%d", p.Items[0].ID), 200, nil)
	var g gameDTO
	get("/games/1234abcd", 200, &g)
	if len(g.Related) != 1 || g.Related[0].Kind != "dlc" {
		t.Errorf("game: %+v", g)
	}
	get("/statistics", 200, nil)
	get("/issues", 200, nil)
	get("/packages/999", 404, nil)
	for _, path := range []string{"?sort=path", "?limit=0", "?limit=501", "?offset=-1", "?missing=1", "?desc=yes", "?sort=name&sort=id", "?titleId=no", "?showSensitive=true", "/packages/-1", "/games/bad"} {
		get(path, 400, nil)
	}
}
