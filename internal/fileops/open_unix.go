//go:build !windows

package fileops

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// Open opens the file at path for reading. The file can still be moved or
// removed while it is open. On Windows, it also cannot be opened for writing; see
// blockWriters for Linux.
func Open(path string) (*os.File, error) {
	return busy(os.OpenFile(path, readNow, 0))
}

// open is Open for a file in a folder.
func (e entry) open() (*os.File, error) { return busy(e.dir.root.OpenFile(e.name, readNow, 0)) }

// readNow keeps open from waiting for a writer if a named pipe took the place of a file.
const readNow = os.O_RDONLY | unix.O_NONBLOCK

// busy makes err ErrInUse if a file server has the file open for a client that has to write
// its changes out first. Without O_NONBLOCK, open would wait for that.
func busy(file *os.File, err error) (*os.File, error) {
	if errors.Is(err, unix.EWOULDBLOCK) {
		return nil, fmt.Errorf("%w: %w", ErrInUse, err)
	}
	return file, err
}

// canStoreOpen is whether storeOpen works. If not, a file cannot be stored that another
// program has written.
const canStoreOpen = true

// storeOpen writes a file to disk that is open for reading.
func storeOpen(file *os.File) error { return flush(file) }

// storeNames writes the names in dir to disk, and those of the directories that lead to it,
// which can be as new as a file in it.
//
// It goes from each open directory to the one above, because by path, another directory
// can take the place of any of them.
func storeNames(dir *folder) error {
	for at := dir.self; ; {
		err := flush(at)
		var above *os.File
		if err == nil {
			above, err = openAbove(at)
		}
		if at != dir.self {
			_ = at.Close()
		}
		if err != nil || above == nil {
			return err
		}
		at = above
	}
}

// openAbove opens the directory above dir. It returns nil if paperflow cannot have created
// dir there, nor any directory above it: that one is on another file system or not writable.
func openAbove(dir *os.File) (*os.File, error) {
	atStep("opening above")
	fd, err := unix.Openat(int(dir.Fd()), "..", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	for err == unix.EINTR {
		fd, err = unix.Openat(int(dir.Fd()), "..", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	}
	if errors.Is(err, fs.ErrPermission) && errors.Is(unix.Faccessat(int(dir.Fd()), "..", unix.W_OK, unix.AT_EACCESS), fs.ErrPermission) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("opening the directory above %s: %w", dir.Name(), err)
	}
	above := os.NewFile(uintptr(fd), filepath.Join(dir.Name(), ".."))
	var here, there unix.Stat_t
	err = errors.Join(unix.Fstat(int(dir.Fd()), &here), unix.Fstat(fd, &there))
	if err != nil || here.Dev != there.Dev || here.Ino == there.Ino {
		_ = above.Close()
		return nil, err
	}
	return above, nil
}

// cannotFlush reports whether err means that a file system does not support flush.
func cannotFlush(err error) bool {
	return errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOTTY)
}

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
			return busy(nil, &os.PathError{Op: "open", Path: e.path(), Err: err})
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

// isUnreachable is for Windows: a server that is gone has other errors here than a missing file.
func isUnreachable(error) bool { return false }

// crossDevice reports whether a rename failed because the file has to be copied
// to another file system. After any other error, copying would fail too, or the
// original could not be removed, or it is no longer there.
func crossDevice(err error) bool { return errors.Is(err, syscall.EXDEV) }
