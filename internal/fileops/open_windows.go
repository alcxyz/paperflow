package fileops

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

// Open opens the file at path for reading. The file can still be moved or
// removed while it is open, which os.Open does not allow on Windows, but other
// programs cannot open it for writing. If one already has, the error is
// ErrInUse.
func Open(path string) (*os.File, error) {
	file, err := open(path, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_DELETE, syscall.FILE_ATTRIBUTE_NORMAL)
	if inUse(err) {
		return nil, fmt.Errorf("%w: %w", ErrInUse, err)
	}
	return file, err
}

// realPath returns a path that leads to the folder until it is closed, see openSelf.
func (e entry) realPath() string { return filepath.Join(e.dir.real, e.name) }

// open is Open for a file in a folder.
func (e entry) open() (*os.File, error) { return Open(e.realPath()) }

// openShared is open for a file that can be open for writing. It does not follow a
// symbolic link, but opens the link itself, which has no content.
func (e entry) openShared() (*os.File, error) {
	return open(e.realPath(), syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE, syscall.FILE_FLAG_OPEN_REPARSE_POINT)
}

// look describes whatever has the name, without following a symbolic link. Unlike an
// open for reading, this also works for a directory and a file that cannot be read. As
// long as the returned file is open, no other one can get the same identity.
func (e entry) look() (*os.File, fs.FileInfo, error) {
	const share = syscall.FILE_SHARE_READ | syscall.FILE_SHARE_WRITE | syscall.FILE_SHARE_DELETE
	file, err := openFor(windows.FILE_READ_ATTRIBUTES, e.realPath(), share, syscall.FILE_FLAG_OPEN_REPARSE_POINT|syscall.FILE_FLAG_BACKUP_SEMANTICS)
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	return file, info, nil
}

// reopen opens the file at e again, in the way that keeps writers out.
func (e entry) reopen(*os.File) (*os.File, error) { return e.open() }

// keepRemovable keeps other programs from opening file, the open file at e, in a way
// that does not allow it to be removed, until the returned function is called. The error
// is ErrInUse if one already has.
func (e entry) keepRemovable(file *os.File) (func(), error) {
	const share = syscall.FILE_SHARE_READ | syscall.FILE_SHARE_DELETE // as in Open
	held, err := openFor(windows.DELETE|windows.FILE_READ_ATTRIBUTES, e.realPath(), share, syscall.FILE_ATTRIBUTE_NORMAL)
	if inUse(err) {
		return nil, fmt.Errorf("%w: %w", ErrInUse, err)
	}
	if err != nil {
		return nil, err
	}
	if err := sameFile(held, file); err != nil {
		_ = held.Close()
		return nil, err
	}
	return func() { _ = held.Close() }, nil
}

// onSameVolume reports whether both directories are on one volume.
func onSameVolume(a, b *folder) bool {
	var infoA, infoB windows.ByHandleFileInformation
	errA := windows.GetFileInformationByHandle(windows.Handle(a.self.Fd()), &infoA)
	errB := windows.GetFileInformationByHandle(windows.Handle(b.self.Fd()), &infoB)
	return errA == nil && errB == nil && infoA.VolumeSerialNumber == infoB.VolumeSerialNumber
}

// canStoreOpen is whether storeOpen works. If not, a file cannot be stored that another
// program has written.
const canStoreOpen = false

// storeOpen does nothing: Windows cannot write out a file that is open for reading.
func storeOpen(*os.File) error { return nil }

// storeNames does nothing, for the same reason.
func storeNames(*folder) error { return nil }

// cannotFlush reports whether err means that a file system does not support flush.
func cannotFlush(err error) bool { return errors.Is(err, windows.ERROR_INVALID_FUNCTION) }

// openSelf opens the directory in a way that keeps it, and those above it, from being
// renamed or removed until it is closed. Its path without links then leads to it, which
// open and renameNew rely on. A link in the configured path can be changed meanwhile.
func openSelf(dir *folder) (*os.File, error) {
	self, err := open(dir.path, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE, syscall.FILE_FLAG_BACKUP_SEMANTICS)
	if inUse(err) {
		return nil, fmt.Errorf("%w: %w", ErrInUse, err)
	}
	if err != nil {
		return nil, err
	}
	info, err := self.Stat()
	if err == nil && !os.SameFile(info, dir.info) {
		err = fmt.Errorf("%s was replaced: %w", dir.path, ErrMoved)
	}
	if err == nil {
		dir.real, err = pathOf(self)
	}
	if err != nil {
		_ = self.Close()
		return nil, err
	}
	return self, nil
}

// pathOf returns the path of an open directory without links.
func pathOf(dir *os.File) (string, error) {
	// Some drives, such as RAM disks, have only a device name (VOLUME_NAME_NT).
	const dosName, deviceName = 0, 2
	path, err := finalPath(dir, dosName)
	if err != nil {
		path, err = finalPath(dir, deviceName)
		path = `\\?\GLOBALROOT` + path
	}
	if err != nil {
		return "", &os.PathError{Op: "resolve", Path: dir.Name(), Err: err}
	}
	return path, nil
}

func finalPath(dir *os.File, flags uint32) (string, error) {
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetFinalPathNameByHandle(windows.Handle(dir.Fd()), &buf[0], uint32(len(buf)), flags)
	if err == nil && int(n) >= len(buf) {
		err = windows.ERROR_INSUFFICIENT_BUFFER
	}
	if err != nil {
		return "", err
	}
	return windows.UTF16ToString(buf[:n]), nil
}

func open(path string, share, flags uint32) (*os.File, error) {
	return openFor(syscall.GENERIC_READ, path, share, flags)
}

func openFor(access uint32, path string, share, flags uint32) (*os.File, error) {
	name, err := syscall.UTF16PtrFromString(longPath(path))
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	handle, err := syscall.CreateFile(name, access, share, nil, syscall.OPEN_EXISTING, flags, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(handle), path), nil
}

// longPath returns path in a form that can be longer than 260 characters. The os
// package does the same for its functions on versions of Windows that need it.
func longPath(path string) string {
	const maxShort = 248 // for directories, the lowest limit
	if len(path) < maxShort || !filepath.IsAbs(path) || strings.HasPrefix(path, `\\?\`) {
		return path
	}
	path = filepath.Clean(path)
	if share, ok := strings.CutPrefix(path, `\\`); ok {
		return `\\?\UNC\` + share
	}
	return `\\?\` + path
}

// inUse reports whether err means that another program has the file open.
func inUse(err error) bool {
	const sharingViolation, lockViolation syscall.Errno = 32, 33
	return errors.Is(err, sharingViolation) || errors.Is(err, lockViolation)
}

// isUnreachable reports whether a server was not found. Go counts that as fs.ErrNotExist.
func isUnreachable(err error) bool { return errors.Is(err, windows.ERROR_BAD_NETPATH) }

// crossDevice reports whether a rename failed because the file has to be copied
// to another file system. After any other error, copying would fail too, or the
// original could not be removed, or it is no longer there.
func crossDevice(err error) bool {
	const notSameDevice syscall.Errno = 17
	return errors.Is(err, notSameDevice)
}
