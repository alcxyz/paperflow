//go:build !linux && !darwin && !windows

package fileops

// renameNew renames src to dst. The error is fs.ErrExist if dst exists.
func renameNew(src, dst entry) error { return renameChecked(src, dst) }

// distinctFiles reports whether each file in the directory is known to have its own
// identity, also compared with a removed one.
func distinctFiles(*folder) bool { return false }
