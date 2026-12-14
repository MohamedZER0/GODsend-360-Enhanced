// Package xbox lists a single operator-authorized FTP endpoint. It never
// fetches files, accepts browser addresses or exposes a generic FTP client.
package xbox

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	errConfig  = errors.New("invalid console configuration")
	errOffline = errors.New("console connection or listing failed")
)

type Service struct {
	mu        sync.Mutex
	endpoint  netip.AddrPort
	low, high int
	file      string
	busy      bool
}
type credentials struct{ Endpoint, User, Password string }

func Open(dir, endpoint, passive string) (*Service, error) {
	s := &Service{file: filepath.Join(dir, "console.json")}
	if endpoint == "" {
		return s, nil
	}
	addr, err := netip.ParseAddrPort(endpoint)
	lo, hi, ok := strings.Cut(passive, "-")
	low, e1 := strconv.Atoi(lo)
	high, e2 := strconv.Atoi(hi)
	if err != nil || !addr.Addr().Is4() || !addr.Addr().IsPrivate() || (addr.Port() != 21 && addr.Port() < 1024) || !ok || e1 != nil || e2 != nil || low < 49152 || high > 65535 || high < low || high-low >= 1024 {
		return nil, errConfig
	}
	s.endpoint, s.low, s.high = addr, low, high
	return s, nil
}
func valid(v string) bool {
	if len(v) == 0 || len(v) > 128 {
		return false
	}
	for _, r := range v {
		if r < 32 || r > 126 {
			return false
		}
	}
	return true
}
func (s *Service) read() (credentials, error) {
	var c credentials
	st, err := os.Lstat(s.file)
	if !s.endpoint.IsValid() || err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > 4096 {
		return c, errConfig
	}
	b, err := os.ReadFile(s.file)
	if err != nil || json.Unmarshal(b, &c) != nil || c.Endpoint != s.endpoint.String() || !valid(c.User) || !valid(c.Password) {
		return credentials{}, errConfig
	}
	return c, nil
}
func (s *Service) Configured() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.read()
	return err == nil
}
func (s *Service) Configure(username, password string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy || !s.endpoint.IsValid() || !valid(username) || !valid(password) {
		return errConfig
	}
	f, err := os.CreateTemp(filepath.Dir(s.file), ".console-*")
	if err != nil {
		return errConfig
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(credentials{s.endpoint.String(), username, password})
	if f.Close() != nil || err != nil || os.Rename(f.Name(), s.file) != nil {
		return errConfig
	}
	return nil
}
func (s *Service) Remove() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy {
		return errConfig
	}
	if err := os.Remove(s.file); err != nil && !os.IsNotExist(err) {
		return errConfig
	}
	return nil
}
func (s *Service) Test(ctx context.Context) error {
	_, err := s.run(ctx, false)
	return err
}
func (s *Service) Inventory(ctx context.Context) (Inventory, error) { return s.run(ctx, true) }
func (s *Service) run(ctx context.Context, inventory bool) (Inventory, error) {
	s.mu.Lock()
	c, err := s.read()
	if err != nil || s.busy {
		s.mu.Unlock()
		return Inventory{}, errConfig
	}
	s.busy = true
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.busy = false; s.mu.Unlock() }()
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	f, err := s.connect(ctx, c)
	if err != nil {
		return Inventory{}, errOffline
	}
	defer f.Close()
	if !inventory {
		return Inventory{}, nil
	}
	v, err := discover(f.list)
	if err == nil {
		err = f.capacity(&v)
	}
	if err != nil {
		return Inventory{}, errOffline
	}
	return v, nil
}
