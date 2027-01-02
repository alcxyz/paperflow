//go:build !windows

package fileops

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

var renameAt = unix.Renameat // replaced in tests

// renameChecked is renameNew where the system has no such rename. It first takes the name
// dst with an empty file, which fails if there is any file, and then replaces that one. So
// only a file that another program puts at dst without regard for the one that is there,
// between the two steps, is replaced. If the empty file is gone right before the second
// step, another program can have created one, and the error is errNameLost.
//
// The empty file is opened for reading only: closing it then causes no IN_CLOSE_WRITE, on
// which Paperless-ngx would consume it. The rename causes IN_MOVED_TO, as any other.
func renameChecked(src, dst entry, last func() error) error {
	if err := takeAndRename(src, dst, last); err != nil {
		return &os.LinkError{Op: "rename", Old: src.path(), New: dst.path(), Err: err}
	}
	return nil
}

func takeAndRename(src, dst entry, last func() error) error {
	info, err := src.lstat()
	if err != nil {
		return err
	}
	if !onSameVolume(src.dir, dst.dir) {
		return unix.EXDEV // before anything is created
	}
	if info.IsDir() {
		// It cannot replace a file, nor a directory that is not empty.
		if _, err := dst.lstat(); err == nil {
			return fs.ErrExist
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return renameOver(src, dst, last)
	}
	if strings.HasPrefix(dst.name, hiddenPrefix) {
		return renameOver(src, dst, last) // a random name, so nothing else creates a file there
	}
	empty, err := reserve(dst)
	if err != nil {
		return err
	}
	lost := false
	err = renameOver(src, dst, func() error {
		if err := last(); err != nil {
			return err
		}
		// Right before the rename: last can take long on a slow share.
		info, err := dst.lstat()
		if lost = errors.Is(err, fs.ErrNotExist) || err == nil && !isReserved(info, empty); lost {
			return errNameLost
		}
		return err
	})
	if err == nil || lost {
		return err
	}
	unreserve(dst, empty)
	if errors.Is(err, fs.ErrExist) {
		// Some servers never replace a file. Another name would not help.
		return fmt.Errorf("replacing the empty file that takes the name: %v", err)
	}
	return err
}

func renameOver(src, dst entry, last func() error) error {
	atStep("renaming")
	for {
		if err := last(); err != nil {
			return err
		}
		err := renameAt(int(src.dir.self.Fd()), src.name, int(dst.dir.self.Fd()), dst.name)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

// reserve creates an empty file. The error is fs.ErrExist if there is any file.
func reserve(at entry) (fs.FileInfo, error) {
	const flags = unix.O_RDONLY | unix.O_CREAT | unix.O_EXCL | unix.O_NOFOLLOW | unix.O_CLOEXEC
	for {
		fd, err := unix.Openat(int(at.dir.self.Fd()), at.name, flags, 0600)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return nil, err
		}
		file := os.NewFile(uintptr(fd), at.path())
		defer func() { _ = file.Close() }()
		return file.Stat()
	}
}

// isReserved reports whether info describes the file made by reserve. The time does not
// count: some file systems, such as the mounts of rclone, set it again later.
func isReserved(info, empty fs.FileInfo) bool {
	return info.Mode().IsRegular() && info.Size() == 0 && sameIdentity(info, empty)
}

// unreserve removes the file made by reserve, unless it was replaced or written to.
func unreserve(at entry, empty fs.FileInfo) {
	if info, err := at.lstat(); err == nil && isReserved(info, empty) {
		_ = at.remove()
	}
}
