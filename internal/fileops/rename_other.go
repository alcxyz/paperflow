//go:build !linux && !darwin && !windows

package fileops

// renameNew renames src to dst. The error is fs.ErrExist if dst exists.
func renameNew(src, dst string) error { return renameChecked(src, dst) }
