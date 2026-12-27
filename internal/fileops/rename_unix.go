//go:build !windows

package fileops

import (
	"errors"
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

// renameChecked is renameNew where the system has no such rename. A file that
// another process creates at dst right before the rename is replaced.
func renameChecked(src, dst entry) error {
	_, err := dst.lstat()
	if err == nil {
		err = fs.ErrExist
	}
	if errors.Is(err, fs.ErrNotExist) {
		atStep("renaming")
		for {
			err = unix.Renameat(int(src.dir.self.Fd()), src.name, int(dst.dir.self.Fd()), dst.name)
			if !errors.Is(err, unix.EINTR) {
				break
			}
		}
	}
	if err != nil {
		return &os.LinkError{Op: "rename", Old: src.path(), New: dst.path(), Err: err}
	}
	return nil
}
