package library

import (
	"errors"
	"io/fs"
	"os"

	"github.com/ncruces/go-sqlite3/vfs"
)

// Scope file permissions to the catalog rather than changing the process
// umask. SQLite creates a new journal for each rollback-mode transaction.
type privateVFS struct{ vfs.VFSFilename }

func init() {
	vfs.Register("library-private", privateVFS{vfs.Find("os").(vfs.VFSFilename)})
}

func (p privateVFS) OpenFilename(name *vfs.Filename, flags vfs.OpenFlag) (vfs.File, vfs.OpenFlag, error) {
	f, actual, err := p.VFSFilename.OpenFilename(name, flags)
	if err != nil {
		return nil, actual, err
	}
	// The OS VFS embeds the underlying file. Restrict the open descriptor
	// before SQLite can write anything into the private catalog directory.
	if name != nil && flags&(vfs.OPEN_MAIN_DB|vfs.OPEN_MAIN_JOURNAL|vfs.OPEN_WAL) != 0 {
		handle, ok := f.(interface {
			Stat() (fs.FileInfo, error)
			Chmod(fs.FileMode) error
		})
		if !ok {
			err = errors.New("catalog VFS cannot enforce permissions")
		} else {
			var st fs.FileInfo
			st, err = handle.Stat()
			if err == nil && (!st.Mode().IsRegular() || !singleLink(st)) {
				err = errors.New("unsafe catalog descriptor")
			}
			if err == nil && st.Mode().Perm() != 0600 {
				err = handle.Chmod(0600)
			}
		}
		if err == nil && flags&vfs.OPEN_WAL != 0 {
			// The driver opens shared memory outside OpenFilename. Reserve its
			// path before it opens the WAL index. Never truncate existing state.
			var shm *os.File
			shm, err = os.OpenFile(name.Database()+"-shm", os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
			if errors.Is(err, fs.ErrExist) {
				err = nil
			} else if err == nil {
				err = shm.Close()
			}
		}
		if err != nil {
			f.Close()
			return nil, actual, err
		}
	}
	return f, actual, nil
}
