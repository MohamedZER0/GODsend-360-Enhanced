//go:build unix

package library

import (
	"fmt"
	"io/fs"
	"syscall"
)

func fileIdentity(info fs.FileInfo) string {
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Ino != 0 {
		return fmt.Sprintf("%x:%x", st.Dev, st.Ino)
	}
	return ""
}

func singleLink(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 1
}
