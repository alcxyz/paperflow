package fileops

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// renameNew renames src to dst. The error is fs.ErrExist if dst exists.
func renameNew(src, dst string) error {
	for {
		err := unix.RenamexNp(src, dst, unix.RENAME_EXCL)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.EINVAL), errors.Is(err, unix.ENOSYS), errors.Is(err, unix.ENOTSUP):
			// Not supported, for example on some network file systems.
			return renameChecked(src, dst)
		}
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
	}
}
