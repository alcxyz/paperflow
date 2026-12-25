//go:build !linux && !darwin

package fileops

import (
	"io/fs"
	"time"
)

// changeTime returns the modification time: the time of the last change of any
// kind is not available here. On Windows, Open keeps other programs from
// changing the file at all.
func changeTime(info fs.FileInfo) time.Time { return info.ModTime() }
