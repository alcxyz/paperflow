//go:build !windows

package fileops

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// Open opens the file at path for reading. The file can still be moved or
// removed while it is open. On Windows, it also cannot be opened for writing; see
// blockWriters for Linux.
func Open(path string) (*os.File, error) {
	return os.Open(path)
}

// open is Open for a file in a folder.
func (e entry) open() (*os.File, error) { return e.dir.root.Open(e.name) }

// openShared is open for a file that can be open for writing. It does not follow a
// symbolic link: the error is ErrChanged then.
func (e entry) openShared() (*os.File, error) {
	// Without O_NONBLOCK, opening a named pipe would wait for a writer. A Root follows
	// links in spite of O_NOFOLLOW.
	const flags = unix.O_RDONLY | unix.O_NONBLOCK | unix.O_NOFOLLOW | unix.O_CLOEXEC
	for {
		fd, err := unix.Openat(int(e.dir.self.Fd()), e.name, flags, 0)
		if err == unix.EINTR {
			continue
		}
		if err == unix.ELOOP {
			return nil, fmt.Errorf("%s is a symbolic link: %w", e.path(), ErrChanged)
		}
		if err != nil {
			return nil, &os.PathError{Op: "open", Path: e.path(), Err: err}
		}
		return os.NewFile(uintptr(fd), e.path()), nil
	}
}

// reopen returns file, the open file at e. blockWriters keeps writers out.
func (e entry) reopen(file *os.File) (*os.File, error) { return file, nil }

// keepRemovable has no effect here: an open file can always be removed.
func (e entry) keepRemovable(*os.File) (func(), error) { return func() {}, nil }

// onSameVolume reports whether both directories are on one file system. A rename can still
// be impossible, see crossDevice.
func onSameVolume(a, b *folder) bool {
	infoA, okA := a.info.Sys().(*syscall.Stat_t)
	infoB, okB := b.info.Sys().(*syscall.Stat_t)
	return okA && okB && infoA.Dev == infoB.Dev
}

// openSelf opens the directory for renameNew.
func openSelf(dir *folder) (*os.File, error) { return dir.root.Open(".") }

// inUse reports whether err means that another program has the file open.
func inUse(error) bool { return false }

// crossDevice reports whether a rename failed because the file has to be copied
// to another file system. After any other error, copying would fail too, or the
// original could not be removed, or it is no longer there.
func crossDevice(err error) bool { return errors.Is(err, syscall.EXDEV) }
