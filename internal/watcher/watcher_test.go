package watcher

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alcxyz/paperflow/internal/config"
	"github.com/alcxyz/paperflow/internal/fileops"
	"github.com/alcxyz/paperflow/internal/ingest"
	"github.com/alcxyz/paperflow/internal/organizer"

	"github.com/fsnotify/fsnotify"
)

func testWatcher(t *testing.T, watchDir string) *Watcher {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := &config.Config{
		WatchDir: watchDir,
		Ingest:   "none",
		Buckets: map[string][]string{
			"pdf":    {"pdf"},
			"images": {"jpg", "jpeg", "png"},
		},
		IngestTypes: config.IngestTypesConfig{
			Types: []string{"pdf"},
		},
		Notifications: config.NotificationsConfig{
			Enabled:     false,
			BatchWindow: "50ms",
			AppName:     "Test",
		},
	}
	w, err := NewWatcher(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func writeTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, timeout time.Duration, condition func() bool) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition was not met before timeout")
}

func mkdirTest(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0755); err != nil {
		t.Fatal(err)
	}
}

func TestHandleEvent_SkipsSubdirectory(t *testing.T) {
	tmp := t.TempDir()
	w := testWatcher(t, tmp)

	subDir := filepath.Join(tmp, "sub")
	mkdirTest(t, subDir)
	subFile := filepath.Join(subDir, "test.pdf")
	writeTestFile(t, subFile, []byte("data"))

	w.handleEvent(subFile)

	if _, err := os.Stat(subFile); err != nil {
		t.Error("file in subdirectory should not have been moved")
	}
}

func TestHandleEvent_SkipsDotfiles(t *testing.T) {
	tmp := t.TempDir()
	w := testWatcher(t, tmp)

	dotFile := filepath.Join(tmp, ".hidden.pdf")
	writeTestFile(t, dotFile, []byte("data"))

	w.handleEvent(dotFile)

	if _, err := os.Stat(dotFile); err != nil {
		t.Error("dotfile should not have been moved")
	}
}

func TestHandleEvent_SkipsExcludedPatterns(t *testing.T) {
	tmp := t.TempDir()
	w := testWatcher(t, tmp)
	w.config.Exclude.Patterns = []string{"*.tmp", "~$*"}

	tmpFile := filepath.Join(tmp, "document.tmp")
	writeTestFile(t, tmpFile, []byte("data"))

	w.handleEvent(tmpFile)

	if _, err := os.Stat(tmpFile); err != nil {
		t.Error("excluded file should not have been moved")
	}

	lockFile := filepath.Join(tmp, "~$document.docx")
	writeTestFile(t, lockFile, []byte("data"))

	w.handleEvent(lockFile)

	if _, err := os.Stat(lockFile); err != nil {
		t.Error("excluded lock file should not have been moved")
	}
}

func TestHandleEvent_SkipsDirectories(t *testing.T) {
	tmp := t.TempDir()
	w := testWatcher(t, tmp)

	dir := filepath.Join(tmp, "pdf")
	mkdirTest(t, dir)

	w.handleEvent(dir)

	if _, err := os.Stat(dir); err != nil {
		t.Error("directory should not have been removed")
	}
}

func TestHandleEvent_SkipsEmptyFiles(t *testing.T) {
	tmp := t.TempDir()
	w := testWatcher(t, tmp)

	emptyFile := filepath.Join(tmp, "empty.pdf")
	writeTestFile(t, emptyFile, []byte{})

	w.handleEvent(emptyFile)

	if _, err := os.Stat(emptyFile); err != nil {
		t.Error("empty file should not have been moved")
	}
}

func TestHandleEvent_SkipsNonExistentFiles(t *testing.T) {
	tmp := t.TempDir()
	w := testWatcher(t, tmp)

	// Should not panic or error.
	w.handleEvent(filepath.Join(tmp, "nonexistent.pdf"))
}

func TestHandleEvent_ProcessesValidFile(t *testing.T) {
	tmp := t.TempDir()
	w := testWatcher(t, tmp)

	src := filepath.Join(tmp, "invoice.pdf")
	writeTestFile(t, src, []byte("pdf data"))

	w.handleEvent(src)

	// Source should be moved.
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Error("source file should have been moved by organizer")
	}
}

func TestNewWatcher_RejectsInvalidSettleDelay(t *testing.T) {
	tmp := t.TempDir()
	cfg := &config.Config{
		WatchDir:      tmp,
		SettleDelay:   "not-a-duration",
		Ingest:        "none",
		Buckets:       map[string][]string{"pdf": {"pdf"}},
		IngestTypes:   config.IngestTypesConfig{Types: []string{"pdf"}},
		Notifications: config.NotificationsConfig{Enabled: false},
	}

	if _, err := NewWatcher(cfg); err == nil {
		t.Fatal("NewWatcher should reject an invalid settle_delay")
	}
}

func TestScheduleEvent_DelaysProcessing(t *testing.T) {
	tmp := t.TempDir()
	w := testWatcher(t, tmp)
	w.settleDelay = 30 * time.Millisecond
	defer w.cancelPending()

	src := filepath.Join(tmp, "invoice.pdf")
	writeTestFile(t, src, []byte("pdf data"))

	w.scheduleEvent(src)

	if _, err := os.Stat(src); err != nil {
		t.Error("file should not be processed before settle delay")
	}

	waitFor(t, 5*time.Second, func() bool {
		_, err := os.Stat(src)
		return os.IsNotExist(err)
	})
}

func TestScheduleEvent_ZeroDelayProcessesImmediately(t *testing.T) {
	tmp := t.TempDir()
	w := testWatcher(t, tmp)
	w.settleDelay = 0

	src := filepath.Join(tmp, "invoice.pdf")
	writeTestFile(t, src, []byte("pdf data"))

	w.scheduleEvent(src)

	waitFor(t, 5*time.Second, func() bool {
		_, err := os.Stat(src)
		return os.IsNotExist(err)
	})
}

func TestScheduleEvent_ResetsDelayForSamePath(t *testing.T) {
	tmp := t.TempDir()
	w := testWatcher(t, tmp)
	// Keep callbacks pending until this test explicitly triggers the new timer.
	w.settleDelay = time.Hour
	defer w.cancelPending()

	src := filepath.Join(tmp, "invoice.pdf")
	writeTestFile(t, src, []byte{})
	w.scheduleEvent(src)
	w.mu.Lock()
	previous := w.pending[src]
	w.mu.Unlock()

	writeTestFile(t, src, []byte("pdf data"))
	w.scheduleEvent(src)
	w.mu.Lock()
	current := w.pending[src]
	w.mu.Unlock()

	if previous == nil || current == nil || current == previous {
		t.Fatal("a repeated event should replace the pending timer")
	}
	if previous.timer.Stop() {
		t.Fatal("the previous timer was still active after the repeated event")
	}
	if !current.timer.Stop() {
		t.Fatal("the replacement timer should still be waiting")
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("file processed before triggering the replacement timer: %v", err)
	}
	current.timer.Reset(0)

	waitFor(t, 5*time.Second, func() bool {
		_, err := os.Stat(src)
		return os.IsNotExist(err)
	})
}

func TestScheduleEvent_SkipsStaleTimer(t *testing.T) {
	tmp := t.TempDir()
	w := testWatcher(t, tmp)
	w.settleDelay = 40 * time.Millisecond
	defer w.cancelPending()

	src := filepath.Join(tmp, "invoice.pdf")
	writeTestFile(t, src, []byte("data"))

	w.scheduleEvent(src)
	w.scheduleEvent(src)

	waitFor(t, 5*time.Second, func() bool {
		_, err := os.Stat(src)
		return os.IsNotExist(err)
	})
}

func TestHandleEvent_WatchDirWithTrailingSlash(t *testing.T) {
	tmp := t.TempDir()
	w := testWatcher(t, tmp+string(filepath.Separator))

	src := filepath.Join(tmp, "invoice.pdf")
	writeTestFile(t, src, []byte("pdf data"))

	w.handleEvent(src)

	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Error("file should be processed when watch_dir has a trailing slash")
	}
}

func TestHandleEvent_SkipsSymlinks(t *testing.T) {
	for _, targetType := range []string{"regular", "directory", "missing"} {
		t.Run(targetType, func(t *testing.T) {
			dir := t.TempDir()
			w := testWatcher(t, dir)
			target := filepath.Join(t.TempDir(), "target")
			switch targetType {
			case "regular":
				writeTestFile(t, target, []byte("synthetic document"))
			case "directory":
				mkdirTest(t, target)
			}
			link := filepath.Join(dir, "document.pdf")
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			w.handleEvent(link)
			if got, err := os.Readlink(link); err != nil || got != target {
				t.Errorf("link changed: target = %q, error = %v", got, err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 1 {
				t.Errorf("unexpected sorting output: %v, %v", entries, err)
			}
		})
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func TestLoop_OverflowRescansDirectory(t *testing.T) {
	tmp := t.TempDir()
	w := testWatcher(t, tmp)
	w.settleDelay = time.Millisecond
	old := filepath.Join(tmp, "old.pdf")
	changed := filepath.Join(tmp, "changed.pdf")
	writeTestFile(t, old, []byte("data"))
	writeTestFile(t, changed, []byte("data"))
	var err error
	if w.existing, err = w.listDir(); err != nil {
		t.Fatal(err)
	}

	errs := make(chan error)
	sigCh := make(chan os.Signal)
	done := make(chan error)
	go func() {
		done <- w.loop(make(chan fsnotify.Event), errs, sigCh, nil, nil, nil)
	}()

	// None of these changes is reported as an event.
	missed := filepath.Join(tmp, "missed.pdf")
	hidden := filepath.Join(tmp, ".hidden.pdf")
	writeTestFile(t, missed, []byte("data"))
	writeTestFile(t, hidden, []byte("data"))
	writeTestFile(t, changed, []byte("new data"))
	errs <- fmt.Errorf("synthetic: %w", fsnotify.ErrEventOverflow)

	waitFor(t, 5*time.Second, func() bool { return !exists(missed) && !exists(changed) })
	sigCh <- os.Interrupt
	if err := <-done; err != nil {
		t.Errorf("loop: %v", err)
	}
	w.shutdown()
	if !exists(old) {
		t.Error("a file that was there before the start should stay in place")
	}
	if !exists(hidden) {
		t.Error("a hidden file should stay in place")
	}
}

func TestRun_StopsWhenDirectoryIsLost(t *testing.T) {
	tests := map[string]func(dir string) error{
		"removed": os.RemoveAll,
		"renamed": func(dir string) error { return os.Rename(dir, dir+".old") },
		"replaced": func(dir string) error {
			if err := os.Rename(dir, dir+".old"); err != nil {
				return err
			}
			return os.Mkdir(dir, 0755)
		},
	}
	for name, lose := range tests {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "inbox")
			mkdirTest(t, dir)
			w := testWatcher(t, dir)
			w.settleDelay = time.Millisecond
			if runtime.GOOS == "windows" {
				w.rootCheckInterval = 50 * time.Millisecond
			}
			done := make(chan error, 1)
			go func() { done <- w.Run() }()

			// A sorted file shows that the watch is active. Keep writing it,
			// since a write before the watch starts causes no event.
			waitFor(t, 5*time.Second, func() bool {
				_ = os.WriteFile(filepath.Join(dir, "probe.pdf"), []byte("data"), 0644)
				return exists(filepath.Join(dir, "pdf"))
			})
			// Windows refuses this while the last probe is being moved.
			waitFor(t, 5*time.Second, func() bool { return lose(dir) == nil })

			select {
			case err := <-done:
				if err == nil {
					t.Error("Run should report the lost directory")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Run kept going without a directory to watch")
			}
		})
	}
}

func TestHandleEvent_SkipsReplacedDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "inbox")
	mkdirTest(t, dir)
	w := testWatcher(t, dir)
	var err error
	if w.root, err = fileops.StatDir(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	mkdirTest(t, dir)
	path := filepath.Join(dir, "scan.pdf")
	writeTestFile(t, path, []byte("data"))

	w.handleEvent(path)
	w.rescan()
	w.shutdown()
	if !exists(path) {
		t.Error("a file in a directory that replaced the watched one should stay in place")
	}
}

// The directory can also be replaced after handleEvent has looked at it.
func TestHandleEvent_ChecksDirectoryBeforeMove(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not rename a directory with an open file in it")
	}
	dir := filepath.Join(t.TempDir(), "inbox")
	mkdirTest(t, dir)
	w := testWatcher(t, dir)
	ingestDir := t.TempDir()
	w.organizer = organizer.NewOrganizer(w.config, &ingest.DirectoryIngester{Dir: ingestDir})
	var err error
	if w.root, err = fileops.StatDir(dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "scan.pdf")
	writeTestFile(t, path, []byte("data"))
	check := w.organizer.CheckDir
	w.organizer.CheckDir = func(info os.FileInfo) error {
		// The directory was opened, and is then no longer at its path.
		if err := os.Rename(dir, dir+".old"); err != nil {
			t.Error(err)
		}
		mkdirTest(t, dir)
		writeTestFile(t, path, []byte("another file"))
		return check(info)
	}

	w.handleEvent(path)
	w.shutdown()
	if !exists(path) || !exists(filepath.Join(dir+".old", "scan.pdf")) {
		t.Error("a file was moved")
	}
	if entries, err := os.ReadDir(ingestDir); err != nil || len(entries) != 0 {
		t.Errorf("ingest directory = %v, %v; want empty", entries, err)
	}
}

func TestNewWatcher_ChecksDirectoryBeforeMove(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "inbox")
	mkdirTest(t, dir)
	w := testWatcher(t, dir)
	var err error
	if w.root, err = fileops.StatDir(dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "scan.pdf")
	writeTestFile(t, path, []byte("data"))
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	mkdirTest(t, dir)
	writeTestFile(t, path, []byte("another file"))
	if _, err := w.organizer.ProcessFile(path); err == nil || !exists(path) {
		t.Errorf("ProcessFile = %v, want an error and the file in place", err)
	}
}

// A file stays where it is while the directory cannot be examined, before the move
// or only once it has begun.
func TestHandleEvent_WaitsForUnknownDirectory(t *testing.T) {
	for _, inMove := range []bool{false, true} {
		t.Run(fmt.Sprintf("in the move: %v", inMove), func(t *testing.T) {
			dir := t.TempDir()
			w := testWatcher(t, dir)
			w.inUseRetry = 200 * time.Millisecond
			var err error
			if w.root, err = fileops.StatDir(dir); err != nil {
				t.Fatal(err)
			}
			var failed, failing atomic.Bool
			failing.Store(true)
			fail := func() error {
				if failing.Load() {
					failed.Store(true)
					return errors.New("synthetic failure")
				}
				return nil
			}
			if inMove {
				w.organizer.CheckDir = func(os.FileInfo) error {
					if err := fail(); err != nil {
						return fmt.Errorf("%w: %w", fileops.ErrDirUnknown, err)
					}
					return nil
				}
			} else {
				statRoot = func(path string) (os.FileInfo, error) {
					if err := fail(); err != nil {
						return nil, err
					}
					return os.Stat(path)
				}
				t.Cleanup(func() { statRoot = fileops.StatDir })
			}
			path := filepath.Join(dir, "scan.pdf")
			writeTestFile(t, path, []byte("data"))

			w.handleEvent(path)
			if !exists(path) || !failed.Load() {
				t.Error("the file was moved from an unknown directory")
			}
			failing.Store(false)
			waitFor(t, 5*time.Second, func() bool { return !exists(path) })
			w.shutdown()
		})
	}
}

// A file that could not be examined at the start is not known to be new.
func TestRescan_LeavesUnknownFiles(t *testing.T) {
	dir := t.TempDir()
	w := testWatcher(t, dir)
	w.settleDelay = time.Millisecond
	unknown, late := filepath.Join(dir, "unknown.pdf"), filepath.Join(dir, "late.pdf")
	writeTestFile(t, unknown, []byte("data"))
	writeTestFile(t, late, []byte("data"))
	w.existing = map[string]os.FileInfo{"unknown.pdf": nil}
	w.rescan()
	waitFor(t, 5*time.Second, func() bool { return !exists(late) })
	w.shutdown()
	if !exists(unknown) {
		t.Error("a file that was there before the start was moved")
	}
}

// A file that was there before the start stays, even if another directory with a
// file of the same name was at the path while the files were examined.
func TestListDir_ReadsOneDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("an open directory cannot be renamed")
	}
	for _, other := range []string{"", "another document"} {
		t.Run(fmt.Sprintf("%q", other), func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "watched")
			path := filepath.Join(dir, "scan.pdf")
			if err := os.Mkdir(dir, 0755); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, path, []byte("data"))
			w := testWatcher(t, dir)
			w.settleDelay = time.Millisecond
			var err error
			if w.root, err = fileops.StatDir(dir); err != nil {
				t.Fatal(err)
			}
			rename := func(from, to string) {
				if err := os.Rename(from, to); err != nil {
					t.Error(err)
				}
			}
			named = func() {
				rename(dir, dir+".old")
				if err := os.Mkdir(dir, 0755); err != nil {
					t.Error(err)
				}
				if other != "" {
					writeTestFile(t, path, []byte(other))
				}
			}
			t.Cleanup(func() { named = func() {} })
			if w.existing, err = w.listDir(); err != nil {
				t.Fatal(err)
			}
			named = func() {}
			if info := w.existing["scan.pdf"]; info == nil || info.Size() != int64(len("data")) {
				t.Errorf("description = %v, want that of the watched directory", info)
			}
			if _, err := w.listDir(); err == nil {
				t.Error("another directory should not be listed")
			}

			rename(dir, dir+".other")
			rename(dir+".old", dir)
			w.rescan()
			if len(w.pending) != 0 {
				t.Error("a file that was there before the start is processed")
			}
			w.shutdown()
		})
	}
}

// One file that cannot be examined does not keep the others from being listed.
func TestListDir_KeepsUnknownFiles(t *testing.T) {
	dir := t.TempDir()
	w := testWatcher(t, dir)
	for _, name := range []string{"broken.pdf", "gone.pdf", "scan.pdf"} {
		writeTestFile(t, filepath.Join(dir, name), []byte("data"))
	}
	if err := os.Mkdir(filepath.Join(dir, "pdf"), 0755); err != nil {
		t.Fatal(err)
	}
	lstat = func(root *os.Root, name string) (os.FileInfo, error) {
		switch name {
		case "broken.pdf":
			return nil, errors.New("synthetic failure")
		case "gone.pdf":
			return nil, os.ErrNotExist
		}
		return root.Lstat(name)
	}
	t.Cleanup(func() { lstat = (*os.Root).Lstat })
	files, err := w.listDir()
	if err != nil {
		t.Fatal(err)
	}
	broken, hasBroken := files["broken.pdf"]
	if len(files) != 2 || !hasBroken || broken != nil || files["scan.pdf"] == nil {
		t.Errorf("files = %v, want the two that are there, with a description of scan.pdf only", files)
	}
}

func TestLoop_ChecksDirectoryWithoutEvents(t *testing.T) {
	w := testWatcher(t, t.TempDir())
	check := make(chan time.Time)
	lost := make(chan bool)
	done := make(chan error)
	go func() {
		done <- w.loop(nil, nil, nil, check, func() bool { return <-lost }, nil)
	}()

	check <- time.Now()
	lost <- false
	check <- time.Now() // Received only if the loop is still running.
	lost <- true
	if err := <-done; err == nil {
		t.Error("loop should report the lost directory")
	}
}

// blockingIngester signals when an ingestion starts and finishes it on demand.
type blockingIngester struct {
	ingest.Ingester
	started, finish chan struct{}
}

func (b *blockingIngester) Ingest(file *os.File, name string) error {
	close(b.started)
	<-b.finish
	return b.Ingester.Ingest(file, name)
}

func TestShutdown_FinishesIngestionAndLeavesItForPaperless(t *testing.T) {
	for _, delay := range []time.Duration{0, time.Millisecond} {
		t.Run(delay.String(), func(t *testing.T) {
			tmp := t.TempDir()
			w := testWatcher(t, tmp)
			w.settleDelay = delay
			archiveDir, ingestDir := t.TempDir(), t.TempDir()
			archiver, err := ingest.NewArchiver(archiveDir, "1h")
			if err != nil {
				t.Fatal(err)
			}
			w.archiver = archiver
			ingester := &blockingIngester{
				Ingester: &ingest.DirectoryIngester{Dir: ingestDir, Archiver: archiver},
				started:  make(chan struct{}),
				finish:   make(chan struct{}),
			}
			w.organizer = organizer.NewOrganizer(w.config, ingester)

			src := filepath.Join(tmp, "invoice.pdf")
			writeTestFile(t, src, []byte("data"))
			w.scheduleEvent(src)
			<-ingester.started

			done := make(chan struct{})
			go func() {
				w.shutdown()
				close(done)
			}()
			select {
			case <-done:
				t.Error("shutdown did not wait for the running ingestion")
			case <-time.After(50 * time.Millisecond):
			}
			close(ingester.finish)
			<-done

			if !exists(filepath.Join(ingestDir, "invoice.pdf")) {
				t.Error("the file was taken before Paperless could see it")
			}
			if entries, err := os.ReadDir(archiveDir); err != nil || len(entries) != 0 {
				t.Errorf("archive = %v, %v; want nothing", entries, err)
			}
		})
	}
}

func TestRetryLater(t *testing.T) {
	dir := t.TempDir()
	w := testWatcher(t, dir)
	w.inUseRetry = time.Millisecond
	path := filepath.Join(dir, "scan.pdf")
	writeTestFile(t, path, []byte("data"))
	w.retryLater(path)
	waitFor(t, 5*time.Second, func() bool { return !exists(path) })
	w.shutdown()

	writeTestFile(t, path, []byte("data"))
	w.retryLater(path)
	if len(w.pending) != 0 || !exists(path) {
		t.Error("nothing should be scheduled after a shutdown")
	}
}

func TestStop(t *testing.T) {
	w := testWatcher(t, t.TempDir())
	w.Stop()
	w.Stop()
	done := make(chan error, 1)
	go func() { done <- w.Run() }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func TestStop_DuringAPICheck(t *testing.T) {
	asked, release := make(chan struct{}, 1), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		asked <- struct{}{}
		<-release
	}))
	defer server.Close()
	defer close(release)

	w := testWatcher(t, t.TempDir())
	w.config.Ingest = config.IngestAPI
	w.config.PaperlessURL = server.URL
	done := make(chan error, 1)
	go func() { done <- w.Run() }()
	<-asked
	w.Stop()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

// The watch must be on the directory that was listed. Another one can be there when it
// starts, and the earlier one can come back later.
func TestRun_FailsIfTheDirectoryIsReplacedAtTheStart(t *testing.T) {
	t.Cleanup(func() { listed, watching = func() {}, func(bool) {} })
	for _, step := range []string{"listed", "opened", "restored"} {
		t.Run(step, func(t *testing.T) {
			parent := filepath.Join(t.TempDir(), "parent")
			dir := filepath.Join(parent, "inbox")
			mkdirTest(t, dir)
			replace := func(at string) {
				if at != step {
					return
				}
				if err := os.Rename(parent, parent+".old"); err != nil {
					if runtime.GOOS == "windows" && step == "opened" {
						step = "" // an open directory cannot be replaced there
						return
					}
					t.Error(err)
				}
				mkdirTest(t, dir)
			}
			listed = func() {
				replace("listed")
				replace("restored")
			}
			watching = func(before bool) {
				if before {
					replace("opened")
				} else if step == "restored" {
					if err := errors.Join(os.Rename(parent, parent+".other"), os.Rename(parent+".old", parent)); err != nil {
						t.Error(err)
					}
				}
			}
			w := testWatcher(t, dir)
			done := make(chan error, 1)
			go func() { done <- w.Run() }()
			select {
			case err := <-done:
				if err == nil {
					t.Error("Run should report the other directory")
				}
			case <-time.After(2 * time.Second):
				w.Stop()
				if err := <-done; err != nil {
					t.Error(err)
				}
				if step != "" {
					t.Error("Run watches another directory")
				}
			}
		})
	}
}

// The watch is on the directory that was listed, even if another one is at its path at
// the moment when the watch is added.
func TestRun_WatchesTheListedDirectory(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("a watch can only be added by path")
	}
	// Renaming the watched directory itself would end the watch.
	parent := filepath.Join(t.TempDir(), "parent")
	dir := filepath.Join(parent, "inbox")
	mkdirTest(t, dir)
	old := filepath.Join(dir, "old.pdf")
	writeTestFile(t, old, []byte("data"))
	added := make(chan struct{})
	watching = func(before bool) {
		if before {
			if err := os.Rename(parent, parent+".old"); err != nil {
				t.Error(err)
			}
			mkdirTest(t, dir)
			return
		}
		if err := errors.Join(os.Rename(parent, parent+".other"), os.Rename(parent+".old", parent)); err != nil {
			t.Error(err)
		}
		close(added)
	}
	t.Cleanup(func() { watching = func(bool) {} })
	w := testWatcher(t, dir)
	w.settleDelay = time.Millisecond
	done := make(chan error, 1)
	go func() { done <- w.Run() }()
	<-added

	writeTestFile(t, filepath.Join(parent+".other", "inbox", "old.pdf"), []byte("data"))
	time.Sleep(100 * time.Millisecond) // for the scan at the start
	writeTestFile(t, filepath.Join(dir, "new.pdf"), []byte("data"))
	waitFor(t, 5*time.Second, func() bool { return !exists(filepath.Join(dir, "new.pdf")) })
	w.Stop()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
	if !exists(old) {
		t.Error("an event in the other directory moved a file that was there before the start")
	}
}

// Each attempt would make another copy if a program changes every new one at once.
func TestHandleEvent_DoesNotRepeatPlacedCopies(t *testing.T) {
	for want, err := range map[int]error{0: fileops.ErrPlaced, 1: fileops.ErrChanged} {
		t.Run(err.Error(), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "scan.pdf")
			writeTestFile(t, path, []byte("data"))
			w := testWatcher(t, dir)
			w.inUseRetry = time.Hour
			defer w.cancelPending()
			w.organizer.CheckDir = func(os.FileInfo) error { return fmt.Errorf("test: %w", err) }
			w.handleEvent(path)
			if len(w.pending) != want || !exists(path) {
				t.Errorf("pending = %d, want %d and the file in place", len(w.pending), want)
			}
		})
	}
}

// The delay starts again if the file is another one by the time it ends, or was changed,
// whether or not there has been an event for that.
func TestScheduleEvent_ProcessesOnlySettledFile(t *testing.T) {
	for name, change := range map[string]func(path string) error{
		"replaced": func(path string) error {
			return errors.Join(os.WriteFile(path+".new", []byte("part"), 0600), os.Rename(path+".new", path))
		},
		"changed": func(path string) error { return os.WriteFile(path, []byte("part of it"), 0600) },
	} {
		for _, late := range []bool{false, true} { // while the timer runs, or once it has ended
			t.Run(fmt.Sprintf("%s, late: %v", name, late), func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "scan.pdf")
				writeTestFile(t, path, []byte("data"))
				w := testWatcher(t, dir)
				var err error
				if w.root, err = fileops.StatDir(dir); err != nil {
					t.Fatal(err)
				}
				w.settleDelay = time.Hour // for the second time
				defer w.cancelPending()
				checked := make(chan struct{})
				statRoot = func(path string) (os.FileInfo, error) {
					defer close(checked)
					if late {
						time.Sleep(20 * time.Millisecond) // for file systems with coarse times
						if err := change(filepath.Join(path, "scan.pdf")); err != nil {
							t.Error(err)
						}
					}
					return os.Stat(path)
				}
				t.Cleanup(func() { statRoot = fileops.StatDir })

				seen := describe(path)
				if !late {
					time.Sleep(20 * time.Millisecond)
					if err := change(path); err != nil {
						t.Fatal(err)
					}
				}
				w.mu.Lock()
				w.startTimer(path, &pendingEvent{seen: seen}, time.Millisecond)
				w.mu.Unlock()
				<-checked
				w.active.Wait()
				w.mu.Lock()
				defer w.mu.Unlock()
				if len(w.pending) != 1 || !exists(path) {
					t.Errorf("pending = %d, want 1 and the file in place", len(w.pending))
				}
			})
		}
	}
}

// Neither a rescan nor a timer that was started before may lead to another copy.
func TestHandle_LeavesPlacedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "scan.pdf")
	writeTestFile(t, path, []byte("data"))
	w := testWatcher(t, dir)
	w.settleDelay = time.Millisecond
	var err error
	if w.root, err = fileops.StatDir(dir); err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	w.organizer.CheckDir = func(os.FileInfo) error {
		attempts.Add(1)
		return fileops.ErrPlaced
	}
	attempt := func() {
		w.rescan()
		waitFor(t, 5*time.Second, func() bool {
			w.mu.Lock()
			defer w.mu.Unlock()
			return len(w.pending) == 0
		})
		w.active.Wait()
	}
	attempt()
	attempt()
	if got := attempts.Load(); got != 1 {
		t.Errorf("attempts = %d, want 1", got)
	}
	time.Sleep(20 * time.Millisecond) // for file systems with coarse times
	writeTestFile(t, path, []byte("same"))
	attempt()
	if got := attempts.Load(); got != 2 {
		t.Errorf("attempts = %d, want 2 after a change", got)
	}

	// The user can add the same file again, which looks the same on Windows.
	events, sigCh, done := make(chan fsnotify.Event), make(chan os.Signal), make(chan error)
	go func() { done <- w.loop(events, nil, sigCh, nil, nil, nil) }()
	events <- fsnotify.Event{Name: path, Op: fsnotify.Create}
	waitFor(t, 5*time.Second, func() bool { return attempts.Load() == 3 })
	sigCh <- os.Interrupt
	if err := <-done; err != nil {
		t.Errorf("loop: %v", err)
	}
	w.shutdown()
}

func TestNewWatcher_RetriesNotBeforeSettled(t *testing.T) {
	cfg := testWatcher(t, t.TempDir()).config
	cfg.SettleDelay = "1m"
	w, err := NewWatcher(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if w.inUseRetry != time.Minute {
		t.Errorf("retry after %v, want the settle delay", w.inUseRetry)
	}
}

// The file that was found to be settled is the one that is processed.
func TestHandle_ProcessesDescribedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "scan.pdf")
	writeTestFile(t, path, []byte("data"))
	w := testWatcher(t, dir)
	w.inUseRetry = time.Hour
	defer w.cancelPending()
	w.handle(path, func(os.FileInfo) bool {
		if err := errors.Join(os.WriteFile(path+".new", []byte("part"), 0600), os.Rename(path+".new", path)); err != nil {
			t.Error(err)
		}
		return true
	})
	if !exists(path) {
		t.Error("another file was moved")
	}
}

// A file that looks like the earlier one can take its name at any time. Once its event has
// arrived, it is only processed after its own delay. The file is the same one here, so that
// only the event tells them apart.
func TestHandle_StopsAtNewerEvent(t *testing.T) {
	for _, step := range []string{"checking the directory", "opening the destination", "closing"} {
		t.Run(step, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "scan.pdf")
			writeTestFile(t, path, []byte("data"))
			w := testWatcher(t, dir)
			var err error
			if w.root, err = fileops.StatDir(dir); err != nil {
				t.Fatal(err)
			}
			w.settleDelay = time.Hour // for the newer event
			defer w.cancelPending()
			arrived := make(chan struct{})
			var once sync.Once
			at := func(now string) {
				if now == step || step == "closing" {
					once.Do(func() {
						w.scheduleEvent(path)
						if step == "closing" {
							w.cancelPending()
						}
						close(arrived)
					})
				}
			}
			statRoot = func(path string) (os.FileInfo, error) {
				at("checking the directory")
				return os.Stat(path)
			}
			t.Cleanup(func() { statRoot = fileops.StatDir })
			check := w.organizer.CheckFile
			w.organizer.CheckFile = func(path string) error {
				defer at("opening the destination") // it is checked again after that
				return check(path)
			}

			seen := describe(path)
			w.mu.Lock()
			w.startTimer(path, &pendingEvent{seen: seen}, time.Millisecond)
			w.mu.Unlock()
			select {
			case <-arrived:
			case <-time.After(5 * time.Second):
				t.Fatal("the file was not processed up to this step")
			}
			w.active.Wait()
			if !exists(path) {
				t.Error("the file was moved before its own delay ended")
			}
		})
	}
}

// Without a delay, only a retry can be pending. It must not keep an event waiting.
func TestHandle_IgnoresRetryWithoutDelay(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "scan.pdf")
	writeTestFile(t, path, []byte("data"))
	w := testWatcher(t, dir)
	w.settleDelay = 0
	w.inUseRetry = time.Hour
	defer w.cancelPending()
	w.retryLater(path)
	w.handleEvent(path)
	if exists(path) {
		t.Error("the file was not moved")
	}
}

// An event counts from its arrival, however long it takes to describe the file.
func TestScheduleEvent_CountsBeforeDescribing(t *testing.T) {
	for _, closing := range []bool{false, true} {
		t.Run(fmt.Sprintf("closing: %v", closing), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "scan.pdf")
			writeTestFile(t, path, []byte("data"))
			w := testWatcher(t, dir)
			w.settleDelay = time.Hour
			defer w.cancelPending()
			w.scheduleEvent(path)
			earlier := w.pending[path]
			stat = func(path string) (os.FileInfo, error) {
				if earlier.timer.Stop() {
					t.Error("the earlier timer still runs")
				}
				if err := w.checkSettled(path); err == nil {
					t.Error("the event does not count yet")
				}
				if closing {
					w.cancelPending()
				}
				return fileops.Describe(path)
			}
			t.Cleanup(func() { stat = fileops.Describe })
			w.scheduleEvent(path)
			if started := w.pending[path].timer != nil; started == closing {
				t.Errorf("timer started = %v, want %v", started, !closing)
			}
		})
	}
}

// A timer that ends while the watcher stops must not start work that nothing waits for.
func TestStartTimer_EndsWithWatcher(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "scan.pdf")
	writeTestFile(t, path, []byte("data"))
	w := testWatcher(t, dir)
	seen := describe(path)
	w.mu.Lock()
	w.startTimer(path, &pendingEvent{seen: seen}, time.Millisecond)
	time.Sleep(20 * time.Millisecond) // the timer now waits for mu, as cancelPending does
	w.closed = true
	w.mu.Unlock()
	time.Sleep(50 * time.Millisecond)
	w.active.Wait()
	if !exists(path) {
		t.Error("the file was processed after the end")
	}
}

// Two attempts for one path could copy the same file twice, or one could move the file that
// the other one is for. The first attempt is held here until the delay of the next event has
// ended.
func TestStart_OneAttemptForEachPath(t *testing.T) {
	for _, delay := range []time.Duration{0, time.Millisecond} {
		t.Run(delay.String(), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "scan.pdf")
			writeTestFile(t, path, []byte("data"))
			w := testWatcher(t, dir)
			w.settleDelay = delay
			var running, attempts atomic.Int32
			started, proceed := make(chan struct{}, 10), make(chan struct{})
			w.organizer.CheckDir = func(os.FileInfo) error {
				if running.Add(1) > 1 {
					t.Error("two attempts are running")
				}
				defer running.Add(-1)
				started <- struct{}{}
				<-proceed
				return nil
			}
			check := w.organizer.CheckFile
			w.organizer.CheckFile = func(path string) error {
				err := check(path)
				if attempts.Add(1) == 1 && !errors.Is(err, errSuperseded) {
					t.Errorf("first attempt: %v, want %v", err, errSuperseded)
				}
				return err
			}
			w.scheduleEvent(path)
			<-started
			for range 3 {
				w.scheduleEvent(path)
			}
			waitFor(t, 5*time.Second, func() bool {
				w.mu.Lock()
				defer w.mu.Unlock()
				return w.pending[path] != nil && w.pending[path].due
			})
			close(proceed)
			waitFor(t, 5*time.Second, func() bool {
				w.mu.Lock()
				defer w.mu.Unlock()
				return !exists(path) && len(w.pending) == 0 && len(w.running) == 0
			})
			w.shutdown()
		})
	}
}

// A file can get a name that is excluded while it is processed. On a file system that ignores
// case, the earlier name still leads to it, so only the event shows that. It counts at each check
// of an attempt, also without a delay, and the last one is right before the rename.
func TestCheckSettled_RenameEndsAttempt(t *testing.T) {
	for _, delay := range []time.Duration{0, time.Hour} {
		t.Run(delay.String(), func(t *testing.T) {
			t.Cleanup(func() { isListed = fileops.IsListed })
			// It returns the number of checks. An event arrives at one of them, unless that is 0.
			attempt := func(eventAt int) (checks int, moved bool) {
				isListed = fileops.IsListed
				dir := t.TempDir()
				path := filepath.Join(dir, "private.pdf")
				writeTestFile(t, path, []byte("data"))
				w := testWatcher(t, dir)
				w.settleDelay = delay
				check := w.organizer.CheckFile
				w.organizer.CheckFile = func(path string) error {
					if checks++; checks == eventAt {
						// What the next attempt finds: no file with that name.
						isListed = func(string) (bool, error) { return false, nil }
						w.scheduleEvent(path)
					}
					err := check(path)
					if got := errors.Is(err, errSuperseded); got != (checks == eventAt) {
						t.Errorf("event at check %d: check %d = %v", eventAt, checks, err)
					}
					return err
				}
				w.mu.Lock()
				w.start(path, &pendingEvent{seen: describe(path)})
				w.mu.Unlock()
				w.active.Wait()
				w.shutdown()
				return checks, !exists(path)
			}
			all, moved := attempt(0)
			if all < 2 || !moved {
				t.Fatalf("without an event: %d checks, moved = %v", all, moved)
			}
			for at := 1; at <= all; at++ {
				if checks, moved := attempt(at); checks != at || moved {
					t.Errorf("event at check %d of %d: %d checks, moved = %v; want the attempt to end", at, all, checks, moved)
				}
			}
		})
	}
}

// A new file does not wait until an earlier one with its name has been ingested.
func TestStart_DoesNotWaitForIngestion(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "scan.pdf")
	w := testWatcher(t, dir)
	w.settleDelay = 0
	ingester := &blockingIngester{
		Ingester: &ingest.DirectoryIngester{Dir: t.TempDir()},
		started:  make(chan struct{}),
		finish:   make(chan struct{}),
	}
	moved := w.organizer.Moved
	w.organizer = organizer.NewOrganizer(w.config, ingester)
	w.organizer.Moved = moved
	writeTestFile(t, path, []byte("data"))
	w.scheduleEvent(path)
	<-ingester.started

	ingester.started = make(chan struct{})
	writeTestFile(t, path, []byte("new data"))
	w.scheduleEvent(path)
	waitFor(t, 5*time.Second, func() bool { return !exists(path) })
	close(ingester.finish)
	w.shutdown()
}

// An attempt whose file is moved must not end the next one when it has ingested that.
func TestFinish_LeavesNextAttempt(t *testing.T) {
	w := testWatcher(t, t.TempDir())
	path := filepath.Join(w.watchDir, "scan.pdf")
	first, second := &attempt{}, &attempt{}
	w.running[path] = first
	w.finish(path, nil) // moved
	w.running[path] = second
	w.finish(path, first) // ingested
	if w.running[path] != second {
		t.Error("the next attempt was ended")
	}
	w.finish(path, second)
	if len(w.running) != 0 {
		t.Error("the next attempt is still running")
	}
}

// Files whose copy was changed at once are left, but not a new one that arrived meanwhile,
// which can look the same.
func TestHandle_PlacedIsNotTheNewFile(t *testing.T) {
	for _, op := range []fsnotify.Op{fsnotify.Write, fsnotify.Create} {
		t.Run(op.String(), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "scan.pdf")
			writeTestFile(t, path, []byte("data"))
			w := testWatcher(t, dir)
			w.settleDelay = 0
			events, signals, done := make(chan fsnotify.Event), make(chan os.Signal), make(chan error)
			go func() { done <- w.loop(events, nil, signals, nil, nil, nil) }()
			var attempts atomic.Int32
			w.organizer.CheckDir = func(os.FileInfo) error {
				if attempts.Add(1) > 1 {
					return nil
				}
				events <- fsnotify.Event{Name: path, Op: op}
				events <- fsnotify.Event{Name: filepath.Join(dir, "other"), Op: fsnotify.Chmod} // once the first is handled
				return fileops.ErrPlaced
			}
			events <- fsnotify.Event{Name: path, Op: fsnotify.Create}
			waitFor(t, 5*time.Second, func() bool {
				w.mu.Lock()
				defer w.mu.Unlock()
				return attempts.Load() > 0 && len(w.running) == 0 && len(w.pending) == 0
			})
			signals <- os.Interrupt
			if err := <-done; err != nil {
				t.Error(err)
			}
			w.shutdown()
			if left := op == fsnotify.Write; exists(path) != left {
				t.Errorf("file in place = %v, want %v", !left, left)
			}
		})
	}
}

// If the directory cannot be listed after lost events, that is tried again.
func TestLoop_RepeatsFailedRescan(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "watched")
	mkdirTest(t, dir)
	w := testWatcher(t, dir)
	w.settleDelay = time.Millisecond
	var err error
	if w.root, err = fileops.StatDir(dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "scan.pdf")
	writeTestFile(t, path, []byte("data"))
	errs, check, signals, done := make(chan error), make(chan time.Time), make(chan os.Signal), make(chan error)
	events := make(chan fsnotify.Event)
	go func() { done <- w.loop(events, errs, signals, check, func() bool { return false }, nil) }()

	if err := os.Rename(dir, dir+".away"); err != nil {
		t.Fatal(err)
	}
	errs <- fsnotify.ErrEventOverflow
	check <- time.Now()                                      // received once the first rescan has failed
	events <- fsnotify.Event{Name: path, Op: fsnotify.Chmod} // and this one after the second
	if err := os.Rename(dir+".away", dir); err != nil {
		t.Fatal(err)
	}
	check <- time.Now()
	waitFor(t, 5*time.Second, func() bool { return !exists(path) })
	writeTestFile(t, path, []byte("data"))
	check <- time.Now()
	signals <- os.Interrupt
	if err := <-done; err != nil {
		t.Error(err)
	}
	if w.rescanDue || len(w.pending) != 0 {
		t.Error("the directory was listed again without need")
	}
	w.shutdown()
}

// A file that has settled is still processed when the watcher stops, also if it has to wait
// for an earlier attempt. One that is still settling is not.
func TestShutdown_ProcessesSettledFile(t *testing.T) {
	for _, delay := range []time.Duration{0, time.Millisecond} {
		for _, settled := range []bool{true, false} {
			if delay == 0 && !settled {
				continue
			}
			t.Run(fmt.Sprintf("%s, settled: %v", delay, settled), func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "scan.pdf")
				writeTestFile(t, path, []byte("data"))
				w := testWatcher(t, dir)
				w.settleDelay = delay
				started, proceed := make(chan struct{}, 10), make(chan struct{})
				w.organizer.CheckDir = func(os.FileInfo) error {
					started <- struct{}{}
					<-proceed
					return nil
				}
				w.scheduleEvent(path)
				<-started
				if !settled {
					w.settleDelay = time.Hour
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				writeTestFile(t, path, []byte("new data"))
				w.scheduleEvent(path)
				waitFor(t, 5*time.Second, func() bool {
					w.mu.Lock()
					defer w.mu.Unlock()
					return w.pending[path] != nil && w.pending[path].due == settled
				})
				w.cancelPending()
				close(proceed)
				w.shutdown()
				if exists(path) == settled {
					t.Errorf("file in place = %v, want %v", !settled, settled)
				}
			})
		}
	}
}

// After an error, the watch may have ended without any other sign.
func TestLoop_ReplacesWatchAfterError(t *testing.T) {
	dir := t.TempDir()
	w := testWatcher(t, dir)
	w.settleDelay = time.Millisecond
	first, second := filepath.Join(dir, "first.pdf"), filepath.Join(dir, "second.pdf")
	writeTestFile(t, first, []byte("data"))
	events, errs, check := make(chan fsnotify.Event), make(chan error), make(chan time.Time)
	signals, done := make(chan os.Signal), make(chan error)
	calls := 0
	rewatch := func() (<-chan fsnotify.Event, <-chan error, error) {
		if calls++; calls == 1 {
			return nil, nil, errors.New("synthetic failure")
		}
		return events, errs, nil
	}
	oldErrs := make(chan error)
	go func() {
		done <- w.loop(make(chan fsnotify.Event), oldErrs, signals, check, func() bool { return false }, rewatch)
	}()
	check <- time.Now() // without an error, the watch stays
	oldErrs <- errors.New("synthetic")
	check <- time.Now()
	check <- time.Now()
	waitFor(t, 5*time.Second, func() bool { return !exists(first) })
	writeTestFile(t, second, []byte("data"))
	events <- fsnotify.Event{Name: second, Op: fsnotify.Create}
	waitFor(t, 5*time.Second, func() bool { return !exists(second) })
	check <- time.Now()
	signals <- os.Interrupt
	if err := <-done; err != nil {
		t.Error(err)
	}
	if calls != 2 {
		t.Errorf("the watch was replaced %d times, want one failure and one success", calls)
	}
	w.shutdown()
}

// The same with the real watch, of which only the error is made up.
func TestRun_WatchesAgainAfterError(t *testing.T) {
	dir := t.TempDir()
	w := testWatcher(t, dir)
	w.settleDelay = time.Millisecond
	w.rootCheckInterval = 20 * time.Millisecond
	watches := make(chan *fsnotify.Watcher, 10)
	newWatch = func() (*fsnotify.Watcher, error) {
		fsw, err := fsnotify.NewWatcher()
		watches <- fsw
		return fsw, err
	}
	t.Cleanup(func() { newWatch = fsnotify.NewWatcher })
	done := make(chan error)
	go func() { done <- w.Run() }()
	(<-watches).Errors <- errors.New("synthetic") // received once Run is in its loop
	second := <-watches
	waitFor(t, 5*time.Second, func() bool { return len(second.WatchList()) == 1 })
	// On Windows, fsnotify can also end the watch by itself.
	for _, dir := range second.WatchList() {
		if err := second.Remove(dir); err != nil {
			t.Fatal(err)
		}
	}
	third := <-watches
	waitFor(t, 5*time.Second, func() bool { return len(third.WatchList()) == 1 })
	path := filepath.Join(dir, "scan.pdf")
	time.Sleep(100 * time.Millisecond) // the rescan is over, so only an event leads to the file
	writeTestFile(t, path, []byte("data"))
	waitFor(t, 5*time.Second, func() bool { return !exists(path) })
	w.Stop()
	if err := <-done; err != nil {
		t.Error(err)
	}
}

// A changed file that cannot be examined for a moment is not forgotten.
func TestRescan_RepeatsForUnknownFile(t *testing.T) {
	dir := t.TempDir()
	w := testWatcher(t, dir)
	w.settleDelay = time.Millisecond
	path := filepath.Join(dir, "scan.pdf")
	writeTestFile(t, path, []byte("data"))
	var err error
	if w.existing, err = w.listDir(); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, []byte("new data"))
	lstat = func(*os.Root, string) (os.FileInfo, error) { return nil, errors.New("synthetic failure") }
	t.Cleanup(func() { lstat = (*os.Root).Lstat })
	if w.rescan() {
		t.Error("the rescan counts as complete")
	}
	lstat = (*os.Root).Lstat
	if !w.rescan() {
		t.Error("the second rescan is not complete")
	}
	waitFor(t, 5*time.Second, func() bool { return !exists(path) })
	w.shutdown()
}

// An original that has a sorted copy stays, whatever events come for it and whatever its
// time is. Only another content, or a file that is added after it was gone, is a new one.
func TestLeave_OnlyContentTells(t *testing.T) {
	// Each way in which paperflow can notice that a file is gone.
	event := func(op fsnotify.Op) func(t *testing.T, w *Watcher, path string) {
		return func(t *testing.T, w *Watcher, path string) {
			w.closed = false
			events, signals, done := make(chan fsnotify.Event), make(chan os.Signal), make(chan error)
			go func() { done <- w.loop(events, nil, signals, nil, nil, nil) }()
			events <- fsnotify.Event{Name: path, Op: op}
			signals <- os.Interrupt
			if err := <-done; err != nil {
				t.Error(err)
			}
			w.cancelPending()
			clear(w.pending)
		}
	}
	for name, notice := range map[string]func(t *testing.T, w *Watcher, path string){
		"attempt": func(_ *testing.T, w *Watcher, path string) { w.handleEvent(path) },
		"remove":  event(fsnotify.Remove),
		"rename":  event(fsnotify.Rename),
		"rescan": func(t *testing.T, w *Watcher, _ string) {
			if !w.rescan() {
				t.Error("rescan failed")
			}
		},
	} {
		t.Run(name, func(t *testing.T) { testLeave(t, notice) })
	}
}

func testLeave(t *testing.T, notice func(t *testing.T, w *Watcher, path string)) {
	for _, tt := range []struct {
		name                 string
		before, after        int // Create events during the attempt, and once it is over
		touch, change, added bool
		stays                bool
	}{
		{"no event", 0, 0, false, false, false, true},
		{"one event", 0, 1, false, false, false, true},
		{"two events", 0, 2, false, false, false, true},
		{"one event before", 1, 0, false, false, false, true},
		{"one event before and one after", 1, 1, false, false, false, true},
		{"two events before", 2, 0, false, false, false, true},
		{"three events", 1, 2, false, false, false, true},
		{"another time", 0, 2, true, false, false, true},
		{"another content with the same time", 0, 2, false, true, false, false},
		{"another content without event", 0, 0, false, true, false, false},
		{"added again", 0, 2, false, false, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "scan.pdf")
			writeTestFile(t, path, []byte("data"))
			info, err := fileops.Describe(path)
			if err != nil {
				t.Fatal(err)
			}
			w := testWatcher(t, dir)
			w.settleDelay = time.Hour // so that no event leads to an attempt here
			w.running[path] = &attempt{}
			events, signals, done := make(chan fsnotify.Event), make(chan os.Signal), make(chan error)
			go func() { done <- w.loop(events, nil, signals, nil, nil, nil) }()
			send := func(times int, op fsnotify.Op) {
				for range times {
					events <- fsnotify.Event{Name: path, Op: op}
				}
				events <- fsnotify.Event{Name: path, Op: fsnotify.Chmod} // received once the others are handled
			}
			send(tt.before, fsnotify.Create)
			w.copied(sha256.Sum256([]byte("data")))(&fileops.Left{Path: path, Sum: sha256.Sum256([]byte("data"))})
			w.organizer.Moved(path)
			send(1, fsnotify.Remove) // for something that was there before, since the file is there
			if tt.added {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				send(1, fsnotify.Remove)
				writeTestFile(t, path, []byte("data"))
			}
			send(tt.after, fsnotify.Create)
			signals <- os.Interrupt
			if err := <-done; err != nil {
				t.Error(err)
			}
			w.cancelPending()
			clear(w.pending)
			for range 2 { // the second time without a new event
				if tt.touch {
					if err := os.Chtimes(path, time.Time{}, time.Now().Add(time.Hour)); err != nil {
						t.Fatal(err)
					}
				}
				if tt.change {
					time.Sleep(20 * time.Millisecond) // for file systems with coarse times
					writeTestFile(t, path, []byte("DATA"))
					tt.change = false
					if tt.after > 0 { // on Windows, only the content then shows it
						if err := os.Chtimes(path, time.Time{}, info.ModTime()); err != nil {
							t.Fatal(err)
						}
					}
				}
				w.handleEvent(path)
				if exists(path) != tt.stays {
					t.Fatalf("file in place = %v, want %v", !tt.stays, tt.stays)
				}
			}
			if !tt.stays {
				return
			}
			// Gone for long enough to be noticed, and added again.
			if err := os.Rename(path, path+".away"); err != nil {
				t.Fatal(err)
			}
			notice(t, w, path)
			if err := os.Rename(path+".away", path); err != nil {
				t.Fatal(err)
			}
			w.handleEvent(path)
			if exists(path) {
				t.Error("a file that was added again stays")
			}
			w.shutdown()
		})
	}
}

// An original that cannot be compared with its copy is neither sorted nor forgotten, and a
// new one in its place does not count as the old one in a later attempt.
func TestLeave_ComparesAgain(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "scan.pdf")
	writeTestFile(t, path, []byte("DATA"))
	w := testWatcher(t, dir)
	w.inUseRetry = time.Hour
	sum := fileops.Sum(sha256.Sum256([]byte("data")))

	w.copied(sum)(&fileops.Left{Path: path, Sum: sum})
	if err := os.Rename(path, path+".away"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0755); err != nil { // cannot be read, for any user
		t.Fatal(err)
	}
	info, err := os.Lstat(path + ".away")
	if err != nil {
		t.Fatal(err)
	}
	stat = func(string) (os.FileInfo, error) { return info, nil }
	t.Cleanup(func() { stat = fileops.Describe })
	if same, err := w.hasCopy(path, info); same || err == nil {
		t.Errorf("hasCopy = %v, %v for a file that cannot be read, want an error", same, err)
	}
	if len(w.placed) != 1 {
		t.Error("the file was forgotten")
	}
	if err := errors.Join(os.Remove(path), os.Rename(path+".away", path)); err != nil {
		t.Fatal(err)
	}

	// The first attempt at the new file ends because another program uses it.
	attempts := 0
	w.organizer.CheckFile = func(string) error {
		if attempts++; attempts == 1 {
			return fileops.ErrInUse
		}
		return nil
	}
	w.handleEvent(path)
	if w.pending[path] == nil || !exists(path) {
		t.Error("the file is not tried again")
	}
	w.handleEvent(path)
	if exists(path) {
		t.Error("the new file counts as the one that has a copy")
	}
	// Once that is sorted, the earlier document can be added again.
	writeTestFile(t, path, []byte("data"))
	w.handleEvent(path)
	if exists(path) {
		t.Error("a file that was added later counts as the original")
	}
	w.shutdown()
}

// Closing a file that another program kept from being read may cause no event.
func TestHandle_RepeatsComparison(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "scan.pdf")
	writeTestFile(t, path, []byte("data"))
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if file, err := os.Open(path); err == nil {
		_ = file.Close()
		t.Skip("a file without permissions can be read here")
	}
	w := testWatcher(t, dir)
	w.inUseRetry = time.Hour
	sum := fileops.Sum(sha256.Sum256([]byte("data")))
	w.copied(sum)(&fileops.Left{Path: path, Sum: sum})
	w.handleEvent(path)
	if w.pending[path] == nil || !exists(path) {
		t.Errorf("tried again = %v, in place = %v; want both", w.pending[path] != nil, exists(path))
	}
	w.shutdown()
}

// A rescan knows nothing new about a file that is being moved, so it does not end that move,
// however often it is repeated. A file that it came across is looked at again after that: the
// event for it can have been lost.
func TestRescan_KeepsRunningAttempt(t *testing.T) {
	for _, delay := range []time.Duration{0, time.Millisecond} {
		t.Run(delay.String(), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "scan.pdf")
			writeTestFile(t, path, []byte("data"))
			w := testWatcher(t, dir)
			w.settleDelay = delay
			moves := 0
			check := w.organizer.CheckFile
			w.organizer.CheckFile = func(path string) error {
				err := check(path)
				if err != nil {
					t.Errorf("the move ends because of a rescan: %v", err)
				}
				return err
			}
			w.organizer.CheckDir = func(os.FileInfo) error {
				for range 3 {
					w.rescan()
					time.Sleep(5 * time.Millisecond) // longer than the delay
				}
				return nil
			}
			finish := w.organizer.Moved
			w.organizer.Moved = func(moved string) {
				if moves++; moves == 1 {
					writeTestFile(t, path, []byte("new data")) // without an event
				}
				finish(moved)
			}
			w.scheduleEvent(path)
			waitFor(t, 5*time.Second, func() bool {
				w.mu.Lock()
				defer w.mu.Unlock()
				return !exists(path) && len(w.pending) == 0 && len(w.running) == 0
			})
			w.shutdown()
			if moves != 2 {
				t.Errorf("sorted %d files, want the new one too", moves)
			}
		})
	}
}

// A file that replaced the one of a running attempt without an event, and that a rescan then
// came across, is processed also if the watcher stops, as long as it has settled by then. That
// must not depend on what is waiting for its path already: each of them is for the earlier file.
func TestRescan_BeforeShutdown(t *testing.T) {
	before := map[string]func(w *Watcher, path string){
		"nothing waits":     func(*Watcher, string) {},
		"an earlier rescan": func(w *Watcher, _ string) { w.rescan() },
		"an earlier event":  func(w *Watcher, path string) { w.scheduleEvent(path) },
		"an earlier retry":  func(w *Watcher, path string) { w.retryAfter(path, time.Hour) },
		"a missing file":    func(w *Watcher, path string) { w.startTimer(path, &pendingEvent{}, w.settleDelay) },
		"two that have ended": func(w *Watcher, path string) {
			w.scheduleEvent(path)
			time.Sleep(3 * w.settleDelay)
			w.rescan()
			time.Sleep(3 * w.settleDelay)
		},
	}
	for name, wait := range before {
		for _, delay := range []time.Duration{0, 10 * time.Millisecond} {
			t.Run(name+"/"+delay.String(), func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "scan.pdf")
				w := testWatcher(t, dir)
				w.settleDelay = delay
				running := &attempt{}
				w.running[path] = running
				w.active.Add(1)
				writeTestFile(t, path, []byte("data"))
				w.mu.Lock()
				locked := name == "a missing file"
				if !locked {
					w.mu.Unlock()
				}
				wait(w, path)
				if locked {
					w.mu.Unlock()
				}
				writeTestFile(t, path, []byte("new data"))
				w.rescan()
				w.rescan()
				waitFor(t, 5*time.Second, func() bool {
					w.mu.Lock()
					defer w.mu.Unlock()
					return w.pending[path].due
				})
				w.cancelPending()
				w.finish(path, running)
				w.active.Done()
				w.shutdown()
				if exists(path) {
					t.Error("the new file was not sorted")
				}
			})
		}
	}
}

// Two documents with the same content can both lose their originals. A file that cannot be read
// is none of them, and does not wait for anything.
func TestHasCopy_SeveralLost(t *testing.T) {
	dir := t.TempDir()
	w := testWatcher(t, dir)
	sum := fileops.Sum(sha256.Sum256([]byte("data")))
	first, second := w.copied(sum), w.copied(sum)
	first(&fileops.Left{Sum: sum})
	second(&fileops.Left{Sum: sum})
	locked := filepath.Join(dir, "locked.pdf")
	writeTestFile(t, locked, []byte("other"))
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	if file, err := os.Open(locked); err == nil {
		_ = file.Close() // it can be read here
	} else if w.handleEvent(locked); exists(locked) {
		t.Error("the file that cannot be read was not sorted")
	}
	for i, name := range []string{"a.pdf", "b.pdf", "c.pdf"} {
		path := filepath.Join(dir, name)
		writeTestFile(t, path, []byte("data"))
		for range 2 { // another event for the same file
			w.handleEvent(path)
		}
		if exists(path) != (i < 2) {
			t.Errorf("%s in place = %v, want that for two files", name, exists(path))
		}
	}
	w.shutdown()
}

// Once a document has its copy, its original can appear at any name until the move has ended,
// for example if it is put back while another document has its name. Nobody may know the name
// even then. So each file with that content waits, and is compared with what is left.
func TestHasCopy_WaitsForMove(t *testing.T) {
	sum := fileops.Sum(sha256.Sum256([]byte("data")))
	for _, tt := range []struct {
		name    string
		content string
		left    func(path string) *fileops.Left
		stays   bool
	}{
		{"original removed", "data", func(string) *fileops.Left { return nil }, false},
		{"original put back", "data", func(path string) *fileops.Left { return &fileops.Left{Path: path, Sum: sum} }, true},
		{"original lost", "data", func(string) *fileops.Left { return &fileops.Left{Sum: sum} }, true},
		{"another document", "other", func(string) *fileops.Left { return &fileops.Left{Sum: sum} }, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "scan_1.pdf")
			w := testWatcher(t, dir)
			w.settleDelay = 0
			done := w.copied(sum)
			writeTestFile(t, path, []byte(tt.content))
			w.scheduleEvent(path)
			idle := func() bool {
				w.mu.Lock()
				defer w.mu.Unlock()
				return len(w.running) == 0
			}
			if tt.content == "data" {
				time.Sleep(50 * time.Millisecond)
				if idle() || !exists(path) {
					t.Error("the file does not wait for the end of the move")
				}
			} else {
				waitFor(t, 5*time.Second, idle) // does not wait
			}
			done(tt.left(path))
			for range 2 {
				waitFor(t, 5*time.Second, idle)
				if exists(path) != tt.stays {
					t.Fatalf("file in place = %v, want %v", !tt.stays, tt.stays)
				}
				w.scheduleEvent(path)
			}
			waitFor(t, 5*time.Second, idle)
			if tt.stays { // it can still be added again
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				w.handleEvent(path)
				writeTestFile(t, path, []byte("data"))
				w.handleEvent(path)
				if exists(path) {
					t.Error("a file that was added again stays")
				}
			}
			w.shutdown()
		})
	}
}

// An event ends the attempt also if a rescan came across the file first, or finds another one
// after it.
func TestRescan_DoesNotHideEvents(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "scan.pdf")
	writeTestFile(t, path, []byte("data"))
	w := testWatcher(t, dir)
	w.settleDelay = time.Hour
	w.running[path] = &attempt{}
	w.rescan()
	if err := w.checkSettled(path); err != nil {
		t.Errorf("after a rescan: %v", err)
	}
	w.scheduleEvent(path)
	for range 2 {
		w.rescan()
		if err := w.checkSettled(path); !errors.Is(err, errSuperseded) {
			t.Errorf("after an event: %v, want %v", err, errSuperseded)
		}
		writeTestFile(t, path, []byte("new data"))
	}
	w.shutdown()
}

// A file that cannot be examined repeats the rescan, which must not start the delay of each
// other file again.
func TestRescan_KeepsDelays(t *testing.T) {
	dir := t.TempDir()
	w := testWatcher(t, dir)
	w.settleDelay = time.Hour
	path := filepath.Join(dir, "scan.pdf")
	writeTestFile(t, path, []byte("data"))
	w.rescan()
	first := w.pending[path]
	w.rescan()
	if first == nil || w.pending[path] != first {
		t.Error("the delay was started again")
	}
	w.shutdown()
}

// A path that leads to a file with another name does not get that file moved. What has changed
// is then found by a rescan.
func TestHandle_NeedsListedName(t *testing.T) {
	t.Cleanup(func() { isListed = fileops.IsListed })
	dir := t.TempDir()
	path := filepath.Join(dir, "scan.pdf")
	for name, tt := range map[string]struct {
		listed, missing bool
		err             error
		rescan, retry   bool
	}{
		"listed":     {listed: true},
		"other name": {rescan: true},
		"unknown":    {err: errors.New("synthetic"), retry: true},
		"gone":       {missing: true},
		"no folder":  {err: fs.ErrNotExist, missing: true},
	} {
		t.Run(name, func(t *testing.T) {
			w := testWatcher(t, dir)
			w.inUseRetry = time.Hour
			w.placed["scan.pdf"] = placedFile{left: &fileops.Left{}}
			_ = os.Remove(path)
			if !tt.missing {
				writeTestFile(t, path, []byte("document"))
			}
			isListed = func(string) (bool, error) { return tt.listed, tt.err }
			w.handleEvent(path)
			if exists(path) == (tt.listed || tt.missing) {
				t.Errorf("file is still there: %v", exists(path))
			}
			if got := len(w.otherName) == 1; got != tt.rescan {
				t.Errorf("rescan = %v", got)
			}
			if got := w.pending[path] != nil; got != tt.retry {
				t.Errorf("tried again: %v", got)
			}
			if _, ok := w.placed["scan.pdf"]; ok != tt.retry {
				t.Errorf("remembered: %v", ok)
			}
			w.cancelPending()
		})
	}
}

// After an event with another name, files that have changed are processed, and no others.
// One that was removed and then added again counts as changed, although it looks the same.
func TestLoop_RescansAfterOtherName(t *testing.T) {
	t.Cleanup(func() { isListed, stat = fileops.IsListed, fileops.Describe })
	dir := t.TempDir()
	untouched, changed, restored := filepath.Join(dir, "untouched.pdf"), filepath.Join(dir, "changed.pdf"), filepath.Join(dir, "restored.pdf")
	w := testWatcher(t, dir)
	w.settleDelay = 20 * time.Millisecond
	for _, path := range []string{untouched, changed, restored} {
		writeTestFile(t, path, []byte("document"))
	}
	var err error
	if w.existing, err = w.listDir(); err != nil {
		t.Fatal(err)
	}
	info := w.existing["restored.pdf"]
	other := filepath.Join(dir, "OTHER~1.PDF") // is never there, but leads to a file
	isListed = func(path string) (bool, error) {
		if path == other {
			return false, nil
		}
		return fileops.IsListed(path)
	}
	stat = func(path string) (fs.FileInfo, error) {
		if path == other {
			return info, nil
		}
		return fileops.Describe(path)
	}
	events, signals, done := make(chan fsnotify.Event), make(chan os.Signal), make(chan error)
	go func() { done <- w.loop(events, nil, signals, nil, nil, nil) }()

	away := filepath.Join(t.TempDir(), "restored.pdf")
	if err := os.Rename(restored, away); err != nil {
		t.Fatal(err)
	}
	events <- fsnotify.Event{Name: restored, Op: fsnotify.Rename}
	events <- fsnotify.Event{Name: filepath.Join(dir, ".hidden"), Op: fsnotify.Write} // the first one is handled now
	waitFor(t, 5*time.Second, func() bool {                                           // and its delay has ended
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.pending[restored] == nil && w.running[restored] == nil
	})
	if err := os.Rename(away, restored); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, changed, []byte("new document"))
	events <- fsnotify.Event{Name: other, Op: fsnotify.Write}
	waitFor(t, 5*time.Second, func() bool { return !exists(changed) && !exists(restored) })
	signals <- os.Interrupt
	if err := <-done; err != nil {
		t.Error(err)
	}
	w.shutdown()
	if !exists(untouched) {
		t.Error("a file that did not change was moved")
	}
}

// Whatever an event says counts before anything looks at a file, which can take long.
func TestLoop_RecordsEventsFirst(t *testing.T) {
	t.Cleanup(func() { isListed, stat = fileops.IsListed, fileops.Describe })
	for _, op := range []fsnotify.Op{fsnotify.Create, fsnotify.Write, fsnotify.Rename, fsnotify.Remove} {
		for _, other := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v other=%v", op, other), func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "scan.pdf") // is there again already
				writeTestFile(t, path, []byte("document"))
				w := testWatcher(t, dir)
				w.settleDelay = time.Hour
				var err error
				if w.existing, err = w.listDir(); err != nil {
					t.Fatal(err)
				}
				running := &attempt{seen: w.existing["scan.pdf"]}
				w.running[path] = running
				event := path
				if other {
					event = filepath.Join(dir, "SCAN~1.PDF")
				}
				looks := 0
				look := func() {
					if looks++; looks > 1 {
						return
					}
					if err := w.checkSettled(path); !errors.Is(err, errSuperseded) {
						t.Errorf("at the first look: checkSettled = %v", err)
					}
					if next := w.pending[path]; next == nil || other && next.seen != running.seen {
						t.Errorf("at the first look: next attempt = %v", next)
					}
					_, known := w.existing["scan.pdf"]
					if gone := op == fsnotify.Rename || op == fsnotify.Remove; known == (gone && !other) {
						t.Errorf("at the first look: known from the start = %v", known)
					}
					if running.created != (op == fsnotify.Create && !other) {
						t.Errorf("at the first look: created = %v", running.created)
					}
				}
				isListed = func(path string) (bool, error) { look(); return fileops.IsListed(path) }
				stat = func(path string) (fs.FileInfo, error) { look(); return fileops.Describe(path) }
				events, signals, done := make(chan fsnotify.Event), make(chan os.Signal), make(chan error)
				go func() { done <- w.loop(events, nil, signals, nil, nil, nil) }()
				events <- fsnotify.Event{Name: event, Op: op}
				signals <- os.Interrupt
				if err := <-done; err != nil {
					t.Error(err)
				}
				if looks == 0 {
					t.Error("nothing looked")
				}
				w.cancelPending()
			})
		}
	}
}

// A move can give an original its name back while something looks for it. That is not forgotten.
func TestForgetGone_KeepsWhatCameBack(t *testing.T) {
	t.Cleanup(func() { stat, named = fileops.Describe, func() {} })
	for _, way := range []string{"rename", "remove", "rescan"} {
		for _, known := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s known=%v", way, known), func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "scan.pdf")
				w := testWatcher(t, dir)
				w.settleDelay = time.Hour
				sum := sha256.Sum256([]byte("document"))
				if known {
					w.copied(sum)(&fileops.Left{Path: path, Sum: sum})
				}
				back := func() { w.copied(sum)(&fileops.Left{Path: path, Sum: sum}) }
				named = back
				if way == "rescan" {
					w.rescan()
				} else {
					looks := 0
					stat = func(path string) (fs.FileInfo, error) {
						if looks++; looks == 3 { // the one after the event is recorded
							back()
						}
						return nil, fs.ErrNotExist
					}
					events, signals, done := make(chan fsnotify.Event), make(chan os.Signal), make(chan error)
					go func() { done <- w.loop(events, nil, signals, nil, nil, nil) }()
					events <- fsnotify.Event{Name: path, Op: map[string]fsnotify.Op{"rename": fsnotify.Rename, "remove": fsnotify.Remove}[way]}
					signals <- os.Interrupt
					if err := <-done; err != nil {
						t.Error(err)
					}
					if looks != 3 {
						t.Errorf("looked %d times", looks)
					}
				}
				if w.placed["scan.pdf"].left == nil {
					t.Error("forgotten")
				}
				w.cancelPending()
			})
		}
	}
}

// A file that a rescan does not find is new if it is there again later.
func TestRescan_ForgetsRemovedFiles(t *testing.T) {
	dir, away := t.TempDir(), t.TempDir()
	w := testWatcher(t, dir)
	w.settleDelay = time.Hour
	path := filepath.Join(dir, "scan.pdf")
	writeTestFile(t, path, []byte("document"))
	var err error
	if w.existing, err = w.listDir(); err != nil {
		t.Fatal(err)
	}
	for _, move := range [][2]string{{path, path}, {path, filepath.Join(away, "scan.pdf")}, {filepath.Join(away, "scan.pdf"), path}} {
		if err := os.Rename(move[0], move[1]); err != nil {
			t.Fatal(err)
		}
		if w.pending[path] != nil {
			t.Error("processed before it was removed")
		}
		if !w.rescan() {
			t.Fatal("rescan failed")
		}
	}
	if w.pending[path] == nil {
		t.Error("a file that was added again is not processed")
	}
	w.cancelPending()
}

// Until it is known which file an event is for, it counts for every file. If that cannot be
// found out, each of them waits again.
func TestScheduleEvent_WithOtherName(t *testing.T) {
	t.Cleanup(func() { stat, isListed = fileops.Describe, fileops.IsListed })
	synthetic := errors.New("synthetic")
	for name, tt := range map[string]struct {
		event                string
		listed               bool
		listErr, statErr     error
		notExamined, restart bool
	}{
		"its own name":  {event: "REPORT.PDF", listed: true},
		"gone":          {event: "REPORT.PDF", statErr: fs.ErrNotExist},
		"no folder":     {event: "REPORT.PDF", listErr: fs.ErrNotExist},
		"other name":    {event: "REPORT.PDF", restart: true},
		"not listed":    {event: "REPORT.PDF", listErr: synthetic, restart: true},
		"not described": {event: "REPORT.PDF", statErr: synthetic, restart: true},
		"hidden":        {event: ".paperflow-1.tmp", notExamined: true},
	} {
		for _, state := range []string{"waiting", "running", "running, rescanned"} {
			t.Run(name+", "+state, func(t *testing.T) {
				dir := t.TempDir()
				path, event := filepath.Join(dir, "private report.pdf"), filepath.Join(dir, tt.event)
				w := testWatcher(t, dir)
				w.settleDelay = time.Hour
				earlier := &pendingEvent{timer: time.NewTimer(time.Hour), look: true}
				if state != "waiting" {
					w.running[path] = &attempt{}
				}
				if state != "running" {
					w.pending[path] = earlier
				}
				examined := false
				isListed = func(string) (bool, error) {
					examined = true
					if state != "waiting" {
						if err := w.checkSettled(path); !errors.Is(err, errSuperseded) || w.pending[path] == nil {
							t.Errorf("meanwhile: checkSettled = %v, tried again: %v", err, w.pending[path] != nil)
						}
						if state == "running" {
							w.pending[path].stop()
							delete(w.pending, path) // for the check after it
						}
					}
					return tt.listed, tt.listErr
				}
				stat = func(string) (fs.FileInfo, error) { return nil, tt.statErr }
				w.scheduleEvent(event)
				if examined == tt.notExamined {
					t.Errorf("examined: %v", examined)
				}
				if got := errors.Is(w.checkSettled(path), errSuperseded); got != tt.restart {
					t.Errorf("superseded: %v", got)
				}
				next := w.pending[path]
				if got := next != nil && next != earlier && next.timer != nil && !next.look; got != tt.restart {
					t.Errorf("the delay started again: %v", got)
				}
				if own := w.pending[event]; own == nil || own.timer == nil {
					t.Error("the file of the event does not wait")
				}
				w.cancelPending()
			})
		}
	}
}

// changeCase renames path to other, which only differs in case. Linux and Wine do nothing if
// they are asked for that directly.
func changeCase(path, other string) error {
	if err := os.Rename(path, other); err != nil {
		return err
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == filepath.Base(path) {
			between := filepath.Join(filepath.Dir(path), ".between")
			return errors.Join(os.Rename(path, between), os.Rename(between, other))
		}
	}
	return nil
}

// In a directory that ignores case, a file that is renamed to another case is only processed
// under its new name.
func TestRun_RenameToOtherCase(t *testing.T) {
	for _, delay := range []time.Duration{0, 50 * time.Millisecond} {
		for _, excluded := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v excluded=%v", delay, excluded), func(t *testing.T) {
				dir := t.TempDir()
				path, renamed := filepath.Join(dir, "private.pdf"), filepath.Join(dir, "PRIVATE.pdf")
				writeTestFile(t, path, []byte("document"))
				if !exists(renamed) {
					t.Skip("needs a directory that ignores case")
				}
				w := testWatcher(t, dir)
				w.settleDelay = delay
				if excluded {
					w.config.Exclude.Patterns = []string{"PRIVATE*"}
				}
				watches := make(chan *fsnotify.Watcher, 1)
				newWatch = func() (*fsnotify.Watcher, error) {
					fsw, err := fsnotify.NewWatcher()
					watches <- fsw
					return fsw, err
				}
				t.Cleanup(func() { newWatch = fsnotify.NewWatcher })
				done := make(chan error)
				go func() { done <- w.Run() }()
				fsw := <-watches
				waitFor(t, 5*time.Second, func() bool { return len(fsw.WatchList()) == 1 })
				if err := changeCase(path, renamed); err != nil {
					t.Fatal(err)
				}
				if !excluded {
					waitFor(t, 5*time.Second, func() bool { return !exists(renamed) })
				}
				time.Sleep(500 * time.Millisecond)
				w.Stop()
				if err := <-done; err != nil {
					t.Error(err)
				}
				if exists(renamed) != excluded {
					t.Errorf("file is still there: %v", !excluded)
				}
				sorted, err := filepath.Glob(filepath.Join(dir, "pdf", "*", "*", "*"))
				if err != nil {
					t.Fatal(err)
				}
				if excluded && len(sorted) != 0 || !excluded && (len(sorted) != 1 || filepath.Base(sorted[0]) != "PRIVATE.pdf") {
					t.Errorf("sorted: %v", sorted)
				}
			})
		}
	}
}
