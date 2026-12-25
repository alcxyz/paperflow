package ingest

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alcxyz/paperflow/internal/fileops"
)

func TestNewArchiver_DisabledWhenEmpty(t *testing.T) {
	a, err := NewArchiver("", "5m")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if a != nil {
		t.Error("expected nil archiver when dir is empty")
	}
}

func TestNewArchiver_InvalidDuration(t *testing.T) {
	_, err := NewArchiver("/tmp/archive", "bad")
	if err == nil {
		t.Error("expected error for invalid duration")
	}
}

func TestArchiver_ScheduleAndWait(t *testing.T) {
	tmp := t.TempDir()
	ingestDir := filepath.Join(tmp, "ingest")
	archiveDir := filepath.Join(tmp, "archive")
	if err := os.MkdirAll(ingestDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Create a file in the ingest dir.
	ingestFile := filepath.Join(ingestDir, "invoice.pdf")
	if err := os.WriteFile(ingestFile, []byte("pdf content"), 0644); err != nil {
		t.Fatal(err)
	}

	a, err := NewArchiver(archiveDir, "50ms")
	if err != nil {
		t.Fatal(err)
	}

	a.Schedule(ingestFile)

	// Wait for the timer to fire.
	time.Sleep(150 * time.Millisecond)

	// File should be gone from ingest dir.
	if _, err := os.Stat(ingestFile); !os.IsNotExist(err) {
		t.Error("file should have been moved from ingest dir")
	}

	// File should be in archive dir with timestamp prefix.
	entries, err := os.ReadDir(archiveDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 archived file, got %d", len(entries))
	}
	name := entries[0].Name()
	if !strings.HasSuffix(name, "_invoice.pdf") {
		t.Errorf("expected timestamp_invoice.pdf, got %q", name)
	}

	// Verify content.
	data, err := os.ReadFile(filepath.Join(archiveDir, name))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "pdf content" {
		t.Errorf("content = %q, want %q", string(data), "pdf content")
	}
}

func TestArchiver_CloseFlushesImmediately(t *testing.T) {
	tmp := t.TempDir()
	ingestDir := filepath.Join(tmp, "ingest")
	archiveDir := filepath.Join(tmp, "archive")
	if err := os.MkdirAll(ingestDir, 0755); err != nil {
		t.Fatal(err)
	}

	ingestFile := filepath.Join(ingestDir, "invoice.pdf")
	if err := os.WriteFile(ingestFile, []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}

	a, err := NewArchiver(archiveDir, "1h") // Long delay.
	if err != nil {
		t.Fatal(err)
	}

	a.Schedule(ingestFile)
	a.Close()

	// File should be archived immediately.
	if _, err := os.Stat(ingestFile); !os.IsNotExist(err) {
		t.Error("file should have been archived on Close")
	}

	entries, err := os.ReadDir(archiveDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 archived file, got %d", len(entries))
	}
}

func TestArchiver_MissingFileSkipped(t *testing.T) {
	tmp := t.TempDir()
	archiveDir := filepath.Join(tmp, "archive")

	a, err := NewArchiver(archiveDir, "50ms")
	if err != nil {
		t.Fatal(err)
	}

	// Schedule a file that doesn't exist.
	a.Schedule(filepath.Join(tmp, "nonexistent.pdf"))

	time.Sleep(150 * time.Millisecond)

	// Archive dir should not have been created (nothing to archive).
	if _, err := os.Stat(archiveDir); !os.IsNotExist(err) {
		entries, _ := os.ReadDir(archiveDir)
		if len(entries) > 0 {
			t.Error("no files should be archived for missing source")
		}
	}
}

func TestArchiver_MultipleFiles(t *testing.T) {
	tmp := t.TempDir()
	ingestDir := filepath.Join(tmp, "ingest")
	archiveDir := filepath.Join(tmp, "archive")
	if err := os.MkdirAll(ingestDir, 0755); err != nil {
		t.Fatal(err)
	}

	files := []string{"a.pdf", "b.pdf", "c.pdf"}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(ingestDir, f), []byte(f), 0644); err != nil {
			t.Fatal(err)
		}
	}

	a, err := NewArchiver(archiveDir, "1h")
	if err != nil {
		t.Fatal(err)
	}

	for _, f := range files {
		a.Schedule(filepath.Join(ingestDir, f))
	}

	a.Close()

	entries, err := os.ReadDir(archiveDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("expected 3 archived files, got %d", len(entries))
	}
}

func TestArchiver_CloseWaitsForRunningArchival(t *testing.T) {
	path := filepath.Join(t.TempDir(), "invoice.pdf")
	if err := os.WriteFile(path, []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}
	a, err := NewArchiver(t.TempDir(), "0s")
	if err != nil {
		t.Fatal(err)
	}
	started, finish := make(chan struct{}), make(chan struct{})
	a.move = func(_, dst string) (string, error) {
		close(started)
		<-finish
		return dst, nil
	}
	a.Schedule(path)
	<-started

	closed := make(chan struct{})
	go func() {
		a.Close()
		close(closed)
	}()
	select {
	case <-closed:
		t.Error("Close did not wait for the running archival")
	case <-time.After(50 * time.Millisecond):
	}
	close(finish)
	<-closed
}

// A file that another program is using is archived once it is free. Other errors
// are final.
func TestArchiver_RetriesFileInUse(t *testing.T) {
	tests := []struct {
		name  string
		err   error
		moves int32
	}{
		{"in use", fileops.ErrInUse, 3},
		{"changed", fileops.ErrChanged, 3},
		{"other error", errors.New("synthetic failure"), 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmp := t.TempDir()
			ingestFile := filepath.Join(tmp, "invoice.pdf")
			if err := os.WriteFile(ingestFile, []byte("data"), 0644); err != nil {
				t.Fatal(err)
			}
			a, err := NewArchiver(filepath.Join(tmp, "archive"), "0s")
			if err != nil {
				t.Fatal(err)
			}
			a.retry = 5 * time.Millisecond
			var moves atomic.Int32
			a.move = func(_, dst string) (string, error) {
				if moves.Add(1) < 3 {
					return "", tt.err
				}
				return dst, nil
			}
			a.Schedule(ingestFile)
			for deadline := time.Now().Add(10 * time.Second); moves.Load() < tt.moves && time.Now().Before(deadline); {
				time.Sleep(time.Millisecond)
			}
			time.Sleep(50 * time.Millisecond) // for a move too many
			if got := moves.Load(); got != tt.moves {
				t.Errorf("moves = %d, want %d", got, tt.moves)
			}
		})
	}
}

// Paperless gets the whole delay to pick up a file that replaced the first one.
func TestArchiver_RetryKeepsTheDelay(t *testing.T) {
	for delay, want := range map[string]time.Duration{"5m": 5 * time.Minute, "0s": inUseRetry} {
		a, err := NewArchiver(t.TempDir(), delay)
		if err != nil {
			t.Fatal(err)
		}
		if a.retry != want {
			t.Errorf("retry for the delay %s = %s, want %s", delay, a.retry, want)
		}
	}
}

// Closing tries once more, and starts no timer that would outlive it.
func TestArchiver_CloseEndsRetries(t *testing.T) {
	tmp := t.TempDir()
	ingestFile := filepath.Join(tmp, "invoice.pdf")
	if err := os.WriteFile(ingestFile, []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}
	a, err := NewArchiver(filepath.Join(tmp, "archive"), "1h")
	if err != nil {
		t.Fatal(err)
	}
	a.retry = time.Millisecond
	var moves atomic.Int32
	a.move = func(string, string) (string, error) {
		moves.Add(1)
		return "", fileops.ErrInUse
	}
	a.Schedule(ingestFile)
	a.Close()
	time.Sleep(50 * time.Millisecond)
	if got := moves.Load(); got != 1 {
		t.Errorf("moves = %d, want 1", got)
	}
}
