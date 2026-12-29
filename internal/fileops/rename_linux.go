package fileops

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// renameNew renames src to dst. The error is fs.ErrExist if dst exists.
func renameNew(src, dst entry) error {
	// The SMB client only looks itself, and then has the server replace any file.
	if fsType, err := fileSystem(dst.dir.self); err != nil || isSMB(fsType) {
		return renameChecked(src, dst)
	}
	for {
		err := unix.Renameat2(int(src.dir.self.Fd()), src.name, int(dst.dir.self.Fd()), dst.name, unix.RENAME_NOREPLACE)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.EINVAL), errors.Is(err, unix.ENOSYS), errors.Is(err, unix.ENOTSUP):
			// Not supported, for example on NFS.
			return renameChecked(src, dst)
		}
		return &os.LinkError{Op: "rename", Old: src.path(), New: dst.path(), Err: err}
	}
}
