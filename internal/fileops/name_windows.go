package fileops

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// listsOneName reports that isListed looks up one name, as quickly as a look at a file, and not
// the whole directory.
const listsOneName = true

// isListed is IsListed for a name in a folder. Windows only lists what the name leads to. That
// can be several files, because a directory can be set to tell case apart.
func (e entry) isListed() (bool, error) {
	path, err := windows.UTF16PtrFromString(longPath(e.realPath()))
	if err != nil {
		return false, err
	}
	var found windows.Win32finddata
	search, err := windows.FindFirstFile(path, &found)
	if IsGone(err) {
		return false, nil
	}
	if err != nil {
		return false, &os.PathError{Op: "FindFirstFile", Path: e.path(), Err: err}
	}
	defer func() { _ = windows.FindClose(search) }()
	for {
		if windows.UTF16ToString(found.FileName[:]) == e.name {
			return true, nil
		}
		err := windows.FindNextFile(search, &found)
		if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
			return false, nil
		}
		if err != nil {
			return false, &os.PathError{Op: "FindNextFile", Path: e.path(), Err: err}
		}
	}
}
