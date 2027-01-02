package fileops

import (
	"fmt"
	"io/fs"
	"path/filepath"
)

// IsListed reports whether the directory of path lists a file under exactly that name. A path
// can lead to a file that has another name: a directory can ignore case or take two forms of
// a character for the same, and Windows can give a file a second, short name. So a path from
// an event, or from before a rename, says nothing about the name that the file has.
//
// Which file another name belongs to is not found out. Files can share an identity, and no
// rule for names holds on every file system.
func IsListed(path string) (bool, error) {
	dir, err := openFolder(filepath.Dir(path))
	if err != nil {
		return false, err
	}
	defer dir.close()
	return entry{dir, filepath.Base(path)}.isListed()
}

// isStill is isUnchanged after a check of the name: it also returns ErrMoved if the directory
// does not list that by now, and ErrDirUnknown if that cannot be found out.
func (e entry) isStill(want fs.FileInfo) error {
	listed, err := e.isListed()
	if err != nil {
		return fmt.Errorf("%w: looking for the name of %s: %w", ErrDirUnknown, e.path(), err)
	}
	if !listed {
		if err := e.is(want); err != nil {
			return err // it is gone, or another file
		}
		return fmt.Errorf("%s has another name: %w", e.path(), ErrMoved)
	}
	return e.isUnchanged(want)
}
