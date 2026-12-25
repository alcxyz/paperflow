package watcher

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alcxyz/paperflow/internal/config"
)

// TestRun_ReportsStartupFailureOnce restarts the watcher as a service manager
// would, with a stand-in for notify-send.
func TestRun_ReportsStartupFailureOnce(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("needs a POSIX shell")
	}
	bin := t.TempDir()
	sent := filepath.Join(bin, "sent")
	script := "#!" + sh + "\necho \"$*\" >>'" + sent + "'\n"
	if err := os.WriteFile(filepath.Join(bin, "notify-send"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	oldDelay := retryDelay
	retryDelay = 0
	t.Cleanup(func() { retryDelay = oldDelay })

	var accept atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !accept.Load() {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer server.Close()

	dir := filepath.Join(t.TempDir(), "inbox")
	w := testWatcher(t, dir) // Also isolates the state directory.
	cfg := *w.config
	cfg.Notifications.Enabled = true
	cfg.Ingest = config.IngestAPI
	cfg.PaperlessURL = server.URL
	cfg.Token = "synthetic"
	start := func() error {
		w, err := NewWatcher(&cfg)
		if err != nil {
			t.Fatal(err)
		}
		return w.Run()
	}
	count := func(title string) int {
		data, _ := os.ReadFile(sent)
		return strings.Count(string(data), title)
	}
	failTwice := func(step, title string, want int) {
		t.Helper()
		for range 2 {
			if err := start(); err == nil {
				t.Fatalf("%s: Run should fail", step)
			}
		}
		if got := count(title); got != want {
			t.Errorf("%s: %q was sent %d times in total, want %d", step, title, got, want)
		}
	}

	failTwice("missing directory", "Failed to start", 1)
	mkdirTest(t, dir)
	failTwice("rejected token", "Startup issue", 1)
	cfg.Token = "other"
	failTwice("another rejected token", "Startup issue", 2)

	accept.Store(true)
	done := make(chan error, 1)
	go func() { done <- start() }()
	waitFor(t, 5*time.Second, func() bool { return count("Started") == 1 })
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Error("Run should report the lost directory")
	}

	accept.Store(false)
	failTwice("missing directory again", "Failed to start", 2)
	mkdirTest(t, dir)
	failTwice("rejected again after a recovery", "Startup issue", 3)
}
