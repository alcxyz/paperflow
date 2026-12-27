//go:build !linux && !windows

package fileops

import (
	"io/fs"
	"os"
)

// look describes whatever has the name, without following a symbolic link. The file is
// nil: APFS on macOS never gives a file the identity of an earlier one.
func (e entry) look() (*os.File, fs.FileInfo, error) {
	info, err := e.lstat()
	return nil, info, err
}
