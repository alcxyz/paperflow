package fileops

import (
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

// look describes whatever has the name, without following a symbolic link. Unlike an
// open for reading, this also works for a link, a pipe and a file that cannot be read.
// As long as the returned file is open, no other one can get the same identity.
func (e entry) look() (*os.File, fs.FileInfo, error) {
	for {
		fd, err := unix.Openat(int(e.dir.self.Fd()), e.name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return nil, nil, &os.PathError{Op: "open", Path: e.path(), Err: err}
		}
		file := os.NewFile(uintptr(fd), e.path())
		info, err := file.Stat()
		if err != nil {
			_ = file.Close()
			return nil, nil, err
		}
		return file, info, nil
	}
}
