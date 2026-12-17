//go:build !linux

package library

import (
	"errors"
	"io/fs"
	"os"
)

// renameNoReplace renames oldPath to newPath after confirming newPath
// is absent. The NAS image is Linux and uses renameat2
// RENAME_NOREPLACE; this portable fallback keeps a small race window
// on other platforms.
func renameNoReplace(oldPath, newPath string) error {
	if _, err := os.Lstat(newPath); err == nil {
		return fs.ErrExist
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Rename(oldPath, newPath)
}
