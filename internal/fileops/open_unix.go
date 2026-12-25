//go:build !windows

package fileops

import "os"

// Open opens the file at path for reading. The file can still be moved or
// removed while it is open.
func Open(path string) (*os.File, error) {
	return os.Open(path)
}

// inUse reports whether err means that another program has the file open.
func inUse(error) bool { return false }
