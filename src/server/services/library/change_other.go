//go:build !linux

package library

import "io/fs"

// Other platforms use identity, size and mtime.
func changeNS(fs.FileInfo) int64 { return 0 }
