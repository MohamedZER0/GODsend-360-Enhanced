package library

import (
	"io/fs"
	"syscall"
)

// Linux ctime also changes when a writer restores a file's mtime.
func changeNS(info fs.FileInfo) int64 {
	if s, ok := info.Sys().(*syscall.Stat_t); ok {
		return s.Ctim.Nano()
	}
	return 0
}
