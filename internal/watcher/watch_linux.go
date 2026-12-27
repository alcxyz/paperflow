package watcher

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/fsnotify/fsnotify"
)

// addWatch starts to watch dir, and returns the path that
// events have for the directory. A watch can only be added by path, but this one leads
// to the open directory, whatever is at its own path by now.
func addWatch(fsw *fsnotify.Watcher, dir *os.File, _ string) (string, error) {
	self := fmt.Sprintf("/proc/self/fd/%d", dir.Fd())
	err := fsw.Add(self)
	if errors.Is(err, fs.ErrNotExist) {
		err = fmt.Errorf("%w (is /proc mounted?)", err)
	}
	return self, err
}
