//go:build !linux

package watcher

import (
	"os"

	"github.com/fsnotify/fsnotify"
)

// addWatch starts to watch the directory at path, where dir was opened. It returns the
// path that events have for the directory.
func addWatch(fsw *fsnotify.Watcher, _ *os.File, path string) (string, error) {
	return path, fsw.Add(path)
}
