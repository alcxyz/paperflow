package fileops

import (
	"os"

	"golang.org/x/sys/windows"
)

// renameNew renames src to dst. The error is fs.ErrExist if dst exists.
func renameNew(src, dst string) error {
	from, err := windows.UTF16PtrFromString(longPath(src))
	if err != nil {
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
	}
	to, err := windows.UTF16PtrFromString(longPath(dst))
	if err != nil {
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
	}
	// Without MOVEFILE_REPLACE_EXISTING, an existing dst is an error.
	if err := windows.MoveFileEx(from, to, 0); err != nil {
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
	}
	return nil
}
