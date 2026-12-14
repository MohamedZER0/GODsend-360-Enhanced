package nas

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"godsend/internal/xbox"
	"godsend/services/library"
	"net/http"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

type fakeConsole struct {
	configured  bool
	connections int
}

func (f *fakeConsole) Configured() bool                      { return f.configured }
func (f *fakeConsole) Configure(user, password string) error { f.configured = true; return nil }
func (f *fakeConsole) Remove() error                         { f.configured = false; return nil }
func (f *fakeConsole) Test(context.Context) error            { f.connections++; return nil }
func (f *fakeConsole) Inventory(context.Context) (xbox.Inventory, error) {
	f.connections++
	return xbox.Inventory{Drives: []xbox.Drive{{Name: "Hdd1"}}, Items: []xbox.Item{{Drive: "Hdd1", Path: "private-folder", Kind: "god"}}}, nil
}

func TestConsoleBoundary(t *testing.T) {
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
	reader := &fakeConsole{}
	c := &Console{reader: reader}
	b.srv, err = New(idx, auth, testNASOrigin, fstest.MapFS{"index.html": {Data: []byte("test")}}, c)
	if err != nil {
		t.Fatal(err)
	}
	defer b.srv.Close()
	post := func(action, body string, status int) {
		w := b.request("POST", consolePath+"/"+action, body, nil)
		if w.Code != status {
			t.Fatalf("%s status %d want %d", action, w.Code, status)
		}
	}
	b.get(consolePath, 401)
	post("inventory", "{}", 401)
	b.login()
	post("test", "{}", 409)
	c.endpoint = "console.test:21"
	post("test", "{}", 409)
	if w := b.request("POST", consolePath+"/inventory", "{}", func(r *http.Request) { r.Header.Del("X-CSRF-Token") }); w.Code != 403 {
		t.Fatal(w.Code)
	}
	post("configure", `{"host":"evil.invalid"}`, 400)
	payload, _ := json.Marshal(map[string]string{"username": "private-folder", "password": b.password})
	post("configure", string(payload), 200)
	b.get(consolePath, 200)
	if reader.connections != 0 {
		t.Fatal("automatic connection")
	}
	post("inventory", `{"path":"../"}`, 400)
	post("test", "{}", 200)
	post("inventory", "{}", 200)
	if !strings.Contains(b.get(consolePath, 200).Body.String(), "Hdd1") {
		t.Fatal("missing drive")
	}
	post("plan", `{"drive":"Hdd1","packageIds":[999]}`, 400)
	post("plan", `{"source":"../"}`, 400)
	c.observed = time.Now().Add(-time.Hour)
	post("plan", `{"drive":"Hdd1","packageIds":[1]}`, 409)
	post("remove", "{}", 200)
	if strings.Contains(b.get(consolePath, 200).Body.String(), "Hdd1") || reader.connections != 2 || reader.configured {
		t.Fatal("removal or connection policy")
	}
}
