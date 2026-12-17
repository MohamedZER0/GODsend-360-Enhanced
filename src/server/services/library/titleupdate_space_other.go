//go:build !linux

package library

import "os"

// downloadsFree degrades to permission bits off Linux (the NAS image is
// Linux); free space is unknown and callers proceed without it.
func downloadsFree(dir string) (free int64, writable bool, known bool) {
	info, err := os.Stat(dir)
	if err != nil {
		return 0, false, false
	}
	return 0, info.Mode().Perm()&0200 != 0, false
}
