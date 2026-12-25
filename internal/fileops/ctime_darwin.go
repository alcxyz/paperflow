package fileops

import (
	"io/fs"
	"syscall"
	"time"
)

// changeTime returns when the file last changed in any way. Unlike the
// modification time, a program cannot set it.
func changeTime(info fs.FileInfo) time.Time {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return info.ModTime()
	}
	return time.Unix(stat.Ctimespec.Unix())
}
