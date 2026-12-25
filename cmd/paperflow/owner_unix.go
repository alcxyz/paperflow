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
