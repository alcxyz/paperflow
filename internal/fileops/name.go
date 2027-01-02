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

// still checks that the file is the one described by want, was not changed since, and has this
// name. The error is ErrMoved if the directory does not list that by now, and ErrDirUnknown if
// that cannot be found out.
func (e entry) still(want fs.FileInfo) lastCheck {
	named := func() error {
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
		return nil
	}
	look := func() error { return e.isUnchanged(want) }
	looking := func() error { atStep("looking"); return nil }
	if listsOneName {
		// Nothing that look compares shows another name there.
		return lastCheck{files: all(looking, named, look)}
	}
	return lastCheck{
		long: func() error {
			err := named()
			atStep("listed")
			return err
		},
		files: all(looking, look),
	}
}
