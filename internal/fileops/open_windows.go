package fileops

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Open opens the file at path for reading. The file can still be moved or
// removed while it is open, which os.Open does not allow on Windows, but other
// programs cannot open it for writing. If one already has, the error is
// ErrInUse.
func Open(path string) (*os.File, error) {
	file, err := open(path, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_DELETE)
	if inUse(err) {
		return nil, fmt.Errorf("%w: %w", ErrInUse, err)
	}
	return file, err
}

// openShared is Open for a file that can be open for writing.
func openShared(path string) (*os.File, error) {
	return open(path, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE)
}

func open(path string, share uint32) (*os.File, error) {
	name, err := syscall.UTF16PtrFromString(longPath(path))
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	handle, err := syscall.CreateFile(name, syscall.GENERIC_READ, share, nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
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
