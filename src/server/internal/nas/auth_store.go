package nas

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/crypto/argon2"
)

const adminFile = "admin.json"

var (
	adminName     = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
	errAdminStore = errors.New("administrator storage unavailable or invalid")
)

// Version 1 fixes the Argon2id work factors. Never accept arbitrary memory
// and CPU parameters from a restored file.
type credential struct {
	Version  int
	Username string
	Salt     []byte
	Hash     []byte
}

func validPassword(p string) bool {
	return len(p) >= 12 && len(p) <= 1024 && strings.TrimSpace(p) != ""
}

func derive(p string, salt []byte) []byte {
	return argon2.IDKey([]byte(p), salt, 3, 64*1024, 2, 32)
}

func (c credential) matches(user, password string) bool {
	// Always do the expensive comparison, even for unknown usernames.
	hash := derive(password, c.Salt)
	return subtle.ConstantTimeCompare(c.Hash, hash) == 1 && user == c.Username
}

func loadAdmin(dir string) (credential, error) {
	path := filepath.Join(dir, adminFile)
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return credential{}, nil
	}
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > 4096 {
		return credential{}, errAdminStore
	}
	b, err := os.ReadFile(path)
	var c credential
	if err != nil || json.Unmarshal(b, &c) != nil || c.Version != 1 || !adminName.MatchString(c.Username) || len(c.Salt) != 16 || len(c.Hash) != 32 {
		return credential{}, errAdminStore
	}
	return c, nil
}

// Setup is for the local CLI only. Run with the server stopped. The caller
// supplies a private data directory outside the immutable library.
func Setup(dataDir, username, password string, reset bool) error {
	if dataDir == "" || !adminName.MatchString(username) || !validPassword(password) {
		return errors.New("require a data directory, 1-64 character username [A-Za-z0-9_.-] and nonblank password of 12-1024 bytes")
	}
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return errAdminStore
	}
	dir, err := os.Lstat(dataDir)
	if err != nil || !dir.IsDir() {
		return errAdminStore
	}
	st, err := os.Lstat(filepath.Join(dataDir, adminFile))
	switch {
	case errors.Is(err, os.ErrNotExist):
		if reset {
			return errors.New("no administrator to reset")
		}
	case err != nil || !st.Mode().IsRegular():
		return errAdminStore
	case !reset:
		return errors.New("administrator already configured")
	}
	return saveAdmin(dataDir, username, password, reset)
}

func saveAdmin(dir, user, password string, replace bool) error {
	c := credential{Version: 1, Username: user, Salt: make([]byte, 16)}
	rand.Read(c.Salt)
	c.Hash = derive(password, c.Salt)
	f, err := os.CreateTemp(dir, ".admin-*")
	if err != nil {
		return errAdminStore
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(c)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return errAdminStore
	}
	path := filepath.Join(dir, adminFile)
	if replace {
		err = os.Rename(f.Name(), path)
	} else {
		// Publish the complete initial record without replacing a concurrent setup.
		err = os.Link(f.Name(), path)
	}
	if err != nil {
		return errAdminStore
	}
	return nil
}
