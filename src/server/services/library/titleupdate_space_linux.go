//go:build linux

package library

import "syscall"

// downloadsFree reports free bytes and writability for the downloads
// directory. Unknown values degrade to known=false so callers proceed
// without a space guarantee rather than failing closed on statfs alone;
// writability is checked with access(2), which observes read-only
// mounts and real credentials.
func downloadsFree(dir string) (free int64, writable bool, known bool) {
	writable = syscall.Access(dir, 0x2) == nil // W_OK
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, writable, false
	}
	if st.Flags&0x1 != 0 { // ST_RDONLY
		writable = false
	}
	return int64(st.Bavail) * int64(st.Bsize), writable, true
}
