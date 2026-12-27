package fileops

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// renameNew renames src to dst. The error is fs.ErrExist if dst exists.
func renameNew(src, dst entry) error {
	for {
		err := unix.RenameatxNp(int(src.dir.self.Fd()), src.name, int(dst.dir.self.Fd()), dst.name, unix.RENAME_EXCL)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.EINVAL), errors.Is(err, unix.ENOSYS), errors.Is(err, unix.ENOTSUP):
			// Not supported, for example on some network file systems.
			return renameChecked(src, dst)
		}
		return &os.LinkError{Op: "rename", Old: src.path(), New: dst.path(), Err: err}
	}
}
