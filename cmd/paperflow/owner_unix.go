//go:build !windows

package main

import (
	"os"
	"syscall"
)

// ownedByCurrentUser reports whether the file at path, described by info,
// belongs to the user running paperflow.
func ownedByCurrentUser(_ string, info os.FileInfo) (bool, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid()), nil
}

// createPrivateTemp creates a temporary file in dir that only the current user
// can open.
func createPrivateTemp(dir, pattern string) (*os.File, error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return nil, err
	}
	// Set the exact mode even when the process has a restrictive umask.
	if err := f.Chmod(0600); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return nil, err
	}
	return f, nil
}
