//go:build !windows

package fileops

import "os"

// Open opens the file at path for reading. The file can still be moved or
// removed while it is open. On Windows, it also cannot be opened for writing; see
// blockWriters for Linux.
func Open(path string) (*os.File, error) {
	return os.Open(path)
}

// openShared is Open for a file that can be open for writing.
func openShared(path string) (*os.File, error) {
	return os.Open(path)
}

// inUse reports whether err means that another program has the file open.
func inUse(error) bool { return false }
