package watcher

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alcxyz/paperflow/internal/config"
	"github.com/alcxyz/paperflow/internal/fileops"

	"golang.org/x/sys/unix"
)

// A program that looks at each file in the watched directory in a way that disturbs the last
// check of the original, without ever changing it, must not lead to more than one copy.
func TestRun_SortsDisturbedFileOnce(t *testing.T) {
	dir, consume := t.TempDir(), t.TempDir()
	other, err := os.MkdirTemp("/dev/shm", "paperflow-test-*")
	if err != nil {
		t.Skipf("no second file system: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(other) })
	var a, b unix.Stat_t
	if err := unix.Stat(dir, &a); err != nil {
		t.Fatal(err)
	}
	if err := unix.Stat(other, &b); err != nil {
		t.Fatal(err)
	}
	if a.Dev == b.Dev {
		t.Skip("no second file system")
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(dir, &fs); err != nil || fs.Type == unix.OVERLAYFS_SUPER_MAGIC {
		t.Skipf("files are not moved off OverlayFS: %v", err)
	}
	if err := os.Symlink(other, filepath.Join(dir, "pdf")); err != nil {
		t.Fatal(err)
	}
	cfg := *testWatcher(t, dir).config
	cfg.SettleDelay, cfg.Ingest, cfg.IngestDir = "10ms", config.IngestDirectory, consume
	w, err := NewWatcher(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	w.inUseRetry = 50 * time.Millisecond
	moved, finish := make(chan struct{}, 100), w.organizer.Moved
	w.organizer.Moved = func(path string, left *fileops.Left) {
		finish(path, left)
		moved <- struct{}{}
	}
	started := make(chan struct{})
	watching = func(before bool) {
		if !before {
			close(started)
		}
	}
	t.Cleanup(func() { watching = func(bool) {} })

	done := make(chan error)
	go func() { done <- w.Run() }()
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
			}
			entries, _ := os.ReadDir(dir)
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), ".paperflow-") {
					if fd, err := unix.Open(filepath.Join(dir, entry.Name()), unix.O_WRONLY|unix.O_NONBLOCK, 0); err == nil {
						_ = unix.Close(fd)
					}
				}
			}
		}
	}()
	<-started
	path := filepath.Join(dir, "scan.pdf")
	// Complete when it appears: paperflow waits for a file that is still being written. Its
	// size makes the comparison take a while.
	complete := filepath.Join(t.TempDir(), "scan.pdf")
	writeTestFile(t, complete, bytes.Repeat([]byte("document"), 4<<20))
	if err := os.Rename(complete, path); err != nil {
		t.Fatal(err)
	}
	select {
	case <-moved:
	case <-time.After(30 * time.Second):
		t.Error("the file was not sorted")
	}
	time.Sleep(time.Second) // for more attempts
	close(stop)
	<-stopped
	w.Stop()
	if err := <-done; err != nil {
		t.Error(err)
	}
	var copies int
	_ = filepath.WalkDir(other, func(_ string, entry os.DirEntry, _ error) error {
		if !entry.IsDir() {
			copies++
		}
		return nil
	})
	ingested, err := os.ReadDir(consume)
	if err != nil || copies != 1 || len(ingested) != 1 {
		t.Errorf("sorted %d times and ingested %d times (%v), want once", copies, len(ingested), err)
	}
	if !exists(path) {
		t.Skip("the program never disturbed the check")
	}
}
