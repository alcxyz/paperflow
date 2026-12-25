package watcher

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHandleEvent_WaitsForFileInUse(t *testing.T) {
	dir := t.TempDir()
	w := testWatcher(t, dir)
	w.inUseRetry = 50 * time.Millisecond
	path := filepath.Join(dir, "scan.pdf")
	writeTestFile(t, path, []byte("data"))

	// Another program, like this handle, usually does not allow moving the file.
	inUse, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	w.handleEvent(path)
	time.Sleep(200 * time.Millisecond)
	if !exists(path) {
		t.Error("a file in use should stay in place")
	}
	sorted := func() int {
		t.Helper()
		files, err := filepath.Glob(filepath.Join(dir, "pdf", "*", "*", "*"))
		if err != nil {
			t.Fatal(err)
		}
		return len(files)
	}
	if sorted() != 0 {
		t.Error("a file in use was copied")
	}

	if err := inUse.Close(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool { return !exists(path) })
	w.shutdown()
	if n := sorted(); n != 1 {
		t.Errorf("%d sorted files, want 1", n)
	}
}
