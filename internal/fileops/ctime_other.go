//go:build !linux && !darwin

package fileops

import (
	"io/fs"
	"time"
)

// changeTime returns the modification time: the time of the last change of any
// kind is not available here. On Windows, a file that a program has open for
// writing can normally not be moved in the first place.
func changeTime(info fs.FileInfo) time.Time { return info.ModTime() }
