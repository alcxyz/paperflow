package fileops

import (
	"os"

	"golang.org/x/sys/windows"
)

// renameNew renames src to dst. The error is fs.ErrExist if dst exists.
// It calls last right before the rename, and ends with an error of that.
func renameNew(src, dst entry, last lastCheck) error {
	from, err := windows.UTF16PtrFromString(longPath(src.realPath()))
	if err != nil {
		return &os.LinkError{Op: "rename", Old: src.path(), New: dst.path(), Err: err}
	}
	to, err := windows.UTF16PtrFromString(longPath(dst.realPath()))
	if err != nil {
		return &os.LinkError{Op: "rename", Old: src.path(), New: dst.path(), Err: err}
	}
	if err := last.run(); err != nil {
		return err
	}
	// Without MOVEFILE_REPLACE_EXISTING, an existing dst is an error.
	if err := windows.MoveFileEx(from, to, 0); err != nil {
		return &os.LinkError{Op: "rename", Old: src.path(), New: dst.path(), Err: err}
	}
	return nil
}
