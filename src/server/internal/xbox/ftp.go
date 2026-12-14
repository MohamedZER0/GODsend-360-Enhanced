package xbox

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type session struct {
	net.Conn
	s        *Service
	reader   *bufio.Reader
	ctx      context.Context
	budget   int64
	requests int
}

func dial(ctx context.Context, a netip.AddrPort) (net.Conn, error) {
	d := net.Dialer{Timeout: 4 * time.Second}
	return d.DialContext(ctx, "tcp4", a.String())
}
func (f *session) deadline() time.Time {
	d, _ := f.ctx.Deadline()
	if v := time.Now().Add(8 * time.Second); v.Before(d) {
		return v
	}
	return d
}
func (f *session) reply(cmd string) (int, string) {
	if f.ctx.Err() != nil || f.SetDeadline(f.deadline()) != nil {
		return 0, ""
	}
	if cmd != "" {
		if _, err := io.WriteString(f.Conn, cmd+"\r\n"); err != nil {
			return 0, ""
		}
	}
	first := ""
	for range 32 {
		line, err := f.reader.ReadSlice('\n')
		if err != nil || len(line) < 4 {
			return 0, ""
		}
		if first == "" {
			first = string(line[:3])
			if line[3] != ' ' && line[3] != '-' {
				return 0, ""
			}
		}
		if string(line[:3]) == first && line[3] == ' ' {
			code, _ := strconv.Atoi(first)
			return code, string(line)
		}
	}
	return 0, ""
}

func (s *Service) connect(ctx context.Context, c credentials) (*session, error) {
	conn, err := dial(ctx, s.endpoint)
	if err != nil {
		return nil, errOffline
	}
	f := &session{Conn: conn, s: s, reader: bufio.NewReader(conn), ctx: ctx, budget: 8 << 20}
	if code, _ := f.reply(""); code == 220 {
		code, _ = f.reply("USER " + c.User)
		if code == 331 {
			code, _ = f.reply("PASS " + c.Password)
		}
		if code == 230 {
			return f, nil
		}
	}
	conn.Close()
	return nil, errOffline
}

var tuple = regexp.MustCompile(`\(([0-9]{1,3}(,[0-9]{1,3}){5})\)`)

func (s *Service) passive(line string) (netip.AddrPort, error) {
	parts := tuple.FindStringSubmatch(line)
	if parts == nil {
		return netip.AddrPort{}, errOffline
	}
	var b [6]byte
	for i, v := range strings.Split(parts[1], ",") {
		n, err := strconv.ParseUint(v, 10, 8)
		if err != nil {
			return netip.AddrPort{}, errOffline
		}
		b[i] = byte(n)
	}
	host := netip.AddrFrom4([4]byte(b[:4]))
	port := int(b[4])*256 + int(b[5])
	if host != s.endpoint.Addr() || port < s.low || port > s.high || uint16(port) == s.endpoint.Port() {
		return netip.AddrPort{}, errOffline
	}
	return netip.AddrPortFrom(host, uint16(port)), nil
}

func (f *session) list(path string) ([]entry, error) {
	f.requests++
	if f.requests > 4096 || len(path) > 512 {
		return nil, errOffline
	}
	code, line := f.reply("PASV")
	if code != 227 {
		return nil, errOffline
	}
	a, err := f.s.passive(line)
	if err != nil {
		return nil, err
	}
	data, err := dial(f.ctx, a)
	if err != nil {
		return nil, errOffline
	}
	defer data.Close()
	if data.SetDeadline(f.deadline()) != nil {
		return nil, errOffline
	}
	code, _ = f.reply("LIST " + path)
	if code != 150 && code != 125 {
		return nil, errOffline
	}
	b, err := io.ReadAll(io.LimitReader(data, min(f.budget, 1<<20)+1))
	f.budget -= int64(len(b))
	if err != nil || f.budget < 0 || len(b) > 1<<20 {
		return nil, errOffline
	}
	if code, _ = f.reply(""); code != 226 && code != 250 {
		return nil, errOffline
	}
	return parse(string(b))
}

type entry struct {
	Name string
	Size int64
	Dir  bool
}

var unix = regexp.MustCompile(`^([d-])[rwxstST-]{9}\s+\d+\s+\S+\s+\S+\s+([0-9]+)\s+\S+\s+\d+\s+\S+\s+(.+)$`)

func parse(raw string) ([]entry, error) {
	var out []entry
	seen := map[string]bool{}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		m := unix.FindStringSubmatch(line)
		if m == nil {
			return nil, errOffline
		}
		name := m[3]
		if name == "." || name == ".." {
			continue
		}
		size, err := strconv.ParseUint(m[2], 10, 42)
		key := strings.ToLower(name)
		if err != nil || !valid(name) || strings.ContainsAny(name, "/\\:*?\"<>|") || strings.HasSuffix(name, ".") || strings.TrimSpace(name) != name || seen[key] {
			return nil, errOffline
		}
		seen[key] = true
		out = append(out, entry{name, int64(size), m[1] == "d"})
	}
	return out, nil
}
