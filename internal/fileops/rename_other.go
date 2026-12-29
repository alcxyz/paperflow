//go:build !linux && !darwin && !windows

package fileops

// renameNew renames src to dst. The error is fs.ErrExist if dst exists.
// It calls last right before the rename, and ends with an error of that.
func renameNew(src, dst entry, last func() error) error { return renameChecked(src, dst, last) }
