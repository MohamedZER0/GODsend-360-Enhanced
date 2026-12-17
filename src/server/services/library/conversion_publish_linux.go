//go:build linux

package library

import (
	"errors"
	"io/fs"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

// renameNoReplace atomically renames oldPath to newPath, failing with
// fs.ErrExist when newPath already exists. It uses renameat2 with
// RENAME_NOREPLACE so publication can never merge into or replace an
// existing output, even under a race. Kernels/filesystems without
// renameat2 fall back to an existence check plus rename; that window
// is documented in the conversion workshop notes.
func renameNoReplace(oldPath, newPath string) error {
	var trap uintptr
	switch runtime.GOARCH {
	case "amd64":
		trap = 316
	case "arm64", "riscv64":
		trap = 276
	case "386":
		trap = 353
	case "arm":
		trap = 382
	}
	if trap != 0 {
		oldPtr, err := syscall.BytePtrFromString(oldPath)
		if err != nil {
			return err
		}
		newPtr, err := syscall.BytePtrFromString(newPath)
		if err != nil {
			return err
		}
		atFDCWD := -100
		const renameNoReplaceFlag = 1
		_, _, errno := syscall.Syscall6(trap,
			uintptr(atFDCWD), uintptr(unsafe.Pointer(oldPtr)),
			uintptr(atFDCWD), uintptr(unsafe.Pointer(newPtr)),
			renameNoReplaceFlag, 0)
		switch errno {
		case 0:
			return nil
		case syscall.EEXIST, syscall.ENOTEMPTY:
			return fs.ErrExist
		case syscall.ENOSYS, syscall.EINVAL, syscall.EOPNOTSUPP:
			// Fall through to the portable path.
		default:
			return errno
		}
	}
	if _, err := os.Lstat(newPath); err == nil {
		return fs.ErrExist
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Rename(oldPath, newPath)
}
