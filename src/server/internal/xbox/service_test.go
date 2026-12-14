package xbox

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"
)

func TestRestriction(t *testing.T) {
	dir := t.TempDir()
	for _, addr := range []string{"localhost:21", "127.0.0.1:21", "169.254.169.254:21", "[::1]:21", "192.0.2.1:21", "10.0.0.2:80"} {
		if _, err := Open(dir, addr, "50000-50100"); err == nil {
			t.Fatal(addr)
		}
	}
	s, err := Open(dir, "10.0.0.2:21", "50000-50100")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"(10,0,0,3,195,80)", "(10,0,0,2,0,21)", "(10,0,0,2,300,3)"} {
		if _, err := s.passive(line); err == nil {
			t.Fatal(line)
		}
	}
	if s.Configure("bad\r\nLIST", "x") == nil || s.Configure("test", "synthetic") != nil || !s.Configured() {
		t.Fatal("configuration")
	}
	st, err := os.Stat(s.file)
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatal("permissions")
	}
	other, _ := Open(dir, "10.0.0.3:21", "50000-50100")
	if other.Configured() {
		t.Fatal("credentials crossed endpoints")
	}
	if s.Remove() != nil || s.Configured() {
		t.Fatal("remove")
	}
	for _, name := range []string{"..\\test", "a/b", "x\rLIST", "*"} {
		if _, err := parse("-rw-r--r-- 1 x x 3 Jan 01 00:00 " + name); err == nil {
			t.Fatal(name)
		}
	}
}

func TestSimulatedConsole(t *testing.T) {
	listen := func() net.Listener {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
		return l
	}
	ctrl, data := listen(), listen()
	port := data.Addr().(*net.TCPAddr).Port
	s := &Service{file: t.TempDir() + "/console.json", endpoint: netip.MustParseAddrPort(ctrl.Addr().String()), low: port, high: port}
	if s.Configure("example", "synthetic") != nil {
		t.Fatal("setup")
	}
	done := make(chan bool, 1)
	go func() {
		for turn := 0; turn < 2; turn++ {
			c, err := ctrl.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			fmt.Fprint(c, "220 FTP\r\n")
			scanner := bufio.NewScanner(c)
			for scanner.Scan() {
				cmd := scanner.Text()
				switch cmd {
				case "USER example":
					fmt.Fprint(c, "331 password\r\n")
				case "PASS synthetic":
					fmt.Fprint(c, "230 welcome\r\n")
				case "PASV":
					fmt.Fprintf(c, "227 (127,0,0,1,%d,%d)\r\n", port/256, port%256)
				case "AVBL /Hdd1":
					fmt.Fprint(c, "213 5000\r\n")
				default:
					const public = "LIST /Hdd1/Content/0000000000000000"
					const pkg = public + "/AAAAAAAA/00007000"
					listings := map[string][]string{
						"LIST /":                 {"Hdd1"},
						"LIST /Hdd1":             {"Content", "Games"},
						"LIST /Hdd1/Games":       {"Title"},
						"LIST /Hdd1/Games/Title": {"-default.xex"},
						"LIST /Hdd1/Content":     {"FFFFFFFFFFFFFFFF", "0000000000000000"},
						public:                   {"AAAAAAAA"}, public + "/AAAAAAAA": {"00007000", "00000001", "00010000"},
						pkg: {"-sample", "sample.data", "-partial"}, pkg + "/sample.data": {"-Data0000", "-Data0001"},
					}
					names, ok := listings[cmd]
					if !ok {
						t.Error("unexpected FTP command")
						return
					}
					fmt.Fprint(c, "150 data\r\n")
					d, err := data.Accept()
					if err != nil {
						return
					}
					for _, name := range names {
						typ := "d"
						if strings.HasPrefix(name, "-") {
							typ = "-"
							name = name[1:]
						}
						fmt.Fprintf(d, "%srwxr-xr-x 1 user group 10 Jan 01 00:00 %s\r\n", typ, name)
					}
					d.Close()
					io.WriteString(c, "226 done\r\n")
				}
			}
		}
		done <- true
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Test(ctx); err != nil {
		t.Fatal(err)
	}
	v, err := s.Inventory(ctx)
	if err != nil || len(v.Items) != 3 || len(v.Drives) != 1 || v.Drives[0].FreeBytes == nil || *v.Drives[0].FreeBytes != 5000 {
		t.Fatal(err, v)
	}
	partial, full := false, false
	for _, i := range v.Items {
		if i.Kind == "god" {
			partial = partial || i.Partial
			full = full || (!i.Partial && i.Size == 30)
		}
	}
	b, _ := json.Marshal(v)
	if !partial || !full || strings.Contains(string(b), "sample") || strings.Contains(string(b), "synthetic") {
		t.Fatal("inventory privacy or segmentation")
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("timeout")
	}
}

func TestDestinationAncestors(t *testing.T) {
	for n := 1; n <= 4; n++ {
		parts := []string{"Hdd1", "Content", "0000000000000000", "00000000", "00007000"}
		i := 0
		_, err := discover(func(_ string) ([]entry, error) {
			e := entry{Name: parts[i], Dir: i != n}
			i++
			return []entry{e}, nil
		})
		if err == nil {
			t.Fatal(n)
		}
	}
}

func TestPublicInventoryKinds(t *testing.T) {
	const base = "/Usb0/Content/0000000000000000/ABCD1234"
	public := map[string]string{
		"000D0000": "xbla", "00000002": "dlc", "000B0000": "update", "00009000": "avatar", "00030000": "theme",
	}
	list := func(path string) ([]entry, error) {
		switch path {
		case "/":
			return []entry{{Name: "Usb0", Dir: true}}, nil
		case "/Usb0":
			return []entry{{Name: "Content", Dir: true}}, nil
		case "/Usb0/Content":
			return []entry{{Name: "0000000000000000", Dir: true}, {Name: "E000000000000001", Dir: true}}, nil
		case "/Usb0/Content/0000000000000000":
			return []entry{{Name: "ABCD1234", Dir: true}}, nil
		case base:
			out := []entry{{Name: "00000001", Dir: true}, {Name: "00010000", Dir: true}, {Name: "00060000", Dir: true}}
			for code := range public {
				out = append(out, entry{Name: code, Dir: true})
			}
			return out, nil
		}
		if _, ok := public[strings.TrimPrefix(path, base+"/")]; !ok {
			t.Fatal("unexpected private lookup")
		}
		return []entry{{Name: "synthetic", Size: 123}}, nil
	}
	inv, err := discover(list)
	if err != nil || len(inv.Items) != len(public) {
		t.Fatal("missing public observations", err)
	}
	for _, item := range inv.Items {
		if item.Kind != public[item.ContentType] || item.MediaID != "" || item.ContentID != "" {
			t.Fatal("incorrect evidence")
		}
		delete(public, item.ContentType)
	}
	if len(public) != 0 {
		t.Fatal("missing content type")
	}
}
