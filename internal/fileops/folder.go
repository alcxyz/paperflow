package fileops

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// folder is an open directory. Another directory can take the place of any
// directory at any time, for example when a disk is unmounted, and the earlier one
// can come back. What is done in a folder is done in the directory that was opened,
// whatever is at its path by then.
type folder struct {
	path string
	real string // the path without links on Windows, see openSelf
	root *os.Root
	self *os.File
	info fs.FileInfo
}

// Replaced in tests.
var (
	statDir      = os.Stat
	sameIdentity = os.SameFile // for files
)

func openFolder(path string) (*folder, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	dir := &folder{path: path, real: path, root: root}
	dir.info, err = root.Stat(".")
	if err == nil {
		dir.self, err = openSelf(dir)
	}
	if err != nil {
		dir.close()
		return nil, err
	}
	return dir, nil
}

func (d *folder) close() {
	if d.self != nil {
		_ = d.self.Close()
	}
	_ = d.root.Close()
}

// confirm returns ErrMoved unless the path of the folder leads to it.
func (d *folder) confirm() error {
	info, err := statDir(d.path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err != nil || !os.SameFile(info, d.info) {
		return fmt.Errorf("%s was replaced: %w", d.path, ErrMoved)
	}
	return nil
}

// entry is a name in a folder. There may be no file with that name.
type entry struct {
	dir  *folder
	name string
}

func (e entry) path() string { return filepath.Join(e.dir.path, e.name) }

// lstat describes the file. It does not follow a symbolic link.
func (e entry) lstat() (fs.FileInfo, error) { return e.dir.root.Lstat(e.name) }

// is returns ErrMoved unless the file is the one described by want.
func (e entry) is(want fs.FileInfo) error {
	seen, info, err := e.look()
	if seen != nil {
		_ = seen.Close()
	}
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %w", ErrMoved, err)
	}
	if err != nil {
		return err
	}
	if !sameIdentity(info, want) {
		return fmt.Errorf("%s: %w", e.path(), ErrMoved)
	}
	return nil
}

// isUnchanged is is, and returns ErrChanged if the file was changed since it was described.
func (e entry) isUnchanged(want fs.FileInfo) error {
	if err := e.is(want); err != nil || !want.Mode().IsRegular() {
		return err
	}
	return checkUnchanged(e, want)
}

func (e entry) remove() error { return e.dir.root.Remove(e.name) }

// removeOnly removes the open file from its name, and no other file that has it.
func (e entry) removeOnly(file *os.File) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if err := e.is(info); err != nil {
		return err
	}
	return removeFile(e)
}

// discard closes the hidden copy that is open as file and removes it, but no other file that
// has its name by now.
func (e entry) discard(file *os.File) {
	_ = e.removeOnly(file)
	_ = file.Close()
}

// openEntries opens the directories of src and dst, which must both be at their
// paths then: if one of them was opened in another tree than the other, the document
// would get there. It calls check with the directory of src.
func openEntries(src, dst string, check CheckDir) (from, to entry, err error) {
	atStep("opening source")
	dir, err := openFolder(filepath.Dir(src))
	if errors.Is(err, fs.ErrNotExist) {
		return from, to, fmt.Errorf("%w: %w", ErrMoved, err)
	}
	if err != nil {
		return from, to, fmt.Errorf("%w: %w", ErrDirUnknown, err)
	}
	from = entry{dir, filepath.Base(src)}
	atStep("opening destination")
	if err = check(dir.info); err == nil {
		to.name = filepath.Base(dst)
		to.dir, err = openFolder(filepath.Dir(dst))
	}
	if err != nil {
		dir.close()
		return entry{}, entry{}, err
	}
	atStep("opened both")
	err = from.dir.confirm()
	if err != nil && !errors.Is(err, ErrMoved) {
		err = fmt.Errorf("%w: %w", ErrDirUnknown, err)
	}
	if err == nil {
		err = to.dir.confirm()
	}
	if err != nil {
		dir.close()
		to.dir.close()
		return entry{}, entry{}, err
	}
	return from, to, nil
}
