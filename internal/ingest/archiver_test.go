package ingest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

// waitArchived waits until dir has want archived files.
func waitArchived(t *testing.T, dir string, want int) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		got := 0
		for _, entry := range entries {
			if !strings.HasPrefix(entry.Name(), ".") {
				got++
			}
		}
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d files were archived, want %d", got, want)
		}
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

	schedule(t, a, ingestFile)

	// Wait for the timer to fire and the file to be moved.
	waitArchived(t, archiveDir, 1)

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

// Paperless may not have seen the file yet, and never finds it in the archive.
func TestArchiver_CloseLeavesPendingFiles(t *testing.T) {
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

	schedule(t, a, ingestFile)
	a.Close()

	if data, err := os.ReadFile(ingestFile); err != nil || string(data) != "data" {
		t.Errorf("file in the ingest directory = %q, %v, want it unchanged", data, err)
	}
	if entries, _ := os.ReadDir(archiveDir); len(entries) != 0 {
		t.Errorf("archive = %v, want nothing", entries)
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
	schedule(t, a, filepath.Join(tmp, "nonexistent.pdf"))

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

	a, err := NewArchiver(archiveDir, "50ms")
	if err != nil {
		t.Fatal(err)
	}

	for _, f := range files {
		schedule(t, a, filepath.Join(ingestDir, f))
	}

	waitArchived(t, archiveDir, len(files))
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
	a.move = func(_ string, _ fileops.Ref, dst string) (string, error) {
		close(started)
		<-finish
		return dst, nil
	}
	schedule(t, a, path)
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
			a.move = func(_ string, _ fileops.Ref, dst string) (string, error) {
				if moves.Add(1) < 3 {
					return "", tt.err
				}
				return dst, nil
			}
			schedule(t, a, ingestFile)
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

// Closing starts no timer that would outlive it, and does not try again before the time.
func TestArchiver_CloseEndsRetries(t *testing.T) {
	for _, during := range []bool{false, true} { // close while waiting to try again, or during an attempt
		t.Run(fmt.Sprintf("during an attempt: %v", during), func(t *testing.T) {
			ingestFile := filepath.Join(t.TempDir(), "invoice.pdf")
			if err := os.WriteFile(ingestFile, []byte("data"), 0644); err != nil {
				t.Fatal(err)
			}
			a, err := NewArchiver(t.TempDir(), "0s")
			if err != nil {
				t.Fatal(err)
			}
			a.retry = 50 * time.Millisecond
			started, finish := make(chan struct{}, 10), make(chan struct{})
			var moves atomic.Int32
			a.move = func(string, fileops.Ref, string) (string, error) {
				moves.Add(1)
				started <- struct{}{}
				<-finish
				return "", fileops.ErrInUse
			}
			schedule(t, a, ingestFile)
			<-started
			if during {
				time.AfterFunc(20*time.Millisecond, func() { close(finish) })
			} else {
				close(finish)
				a.active.Wait()
			}
			a.Close()
			time.Sleep(100 * time.Millisecond)
			if got := moves.Load(); got != 1 {
				t.Errorf("moves = %d, want 1", got)
			}
			if _, err := os.Stat(ingestFile); err != nil {
				t.Error(err)
			}
		})
	}
}

// schedule ingests the content of the file at path under its name, and schedules that.
// The file can be missing.
func schedule(t *testing.T, a *Archiver, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		a.Schedule(path, fileops.Ref{})
		return
	}
	src := filepath.Join(t.TempDir(), filepath.Base(path))
	if err := errors.Join(err, os.Remove(path), os.WriteFile(src, data, 0644)); err != nil {
		t.Fatal(err)
	}
	ingester := &DirectoryIngester{Dir: filepath.Dir(path), Archiver: a}
	if err := ingester.Ingest(openFile(t, src), filepath.Base(path)); err != nil {
		t.Fatal(err)
	}
}

// Paperless can take a document before it is archived, and another file can then get its
// name, or another directory its place. That file is left for Paperless.
func TestArchiver_ArchivesOnlyTheDocument(t *testing.T) {
	replace := func(path, content string) error {
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		return errors.Join(os.Rename(path, path+".old"), os.WriteFile(path, []byte(content), 0644), os.Chtimes(path, info.ModTime(), info.ModTime()))
	}
	tests := []struct {
		name     string
		change   func(path string) error
		archived bool
	}{
		{"unchanged", func(string) error { return nil }, true},
		{"another file of the same size and time", func(path string) error { return replace(path, "DOCUMENT") }, false},
		// A new file can get the identity of one that was removed.
		{"another file with the same identity", func(path string) error { return os.WriteFile(path, []byte("DOCUMENT"), 0644) }, false},
		{"another directory", func(path string) error {
			dir := filepath.Dir(path)
			return errors.Join(os.Rename(dir, dir+".old"), os.Mkdir(dir, 0755), os.WriteFile(path, []byte("document"), 0644))
		}, false},
		// Some network file systems change it.
		{"new identity", func(path string) error { return replace(path, "document") }, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmp := t.TempDir()
			ingestDir, archiveDir := filepath.Join(tmp, "ingest"), filepath.Join(tmp, "archive")
			a, err := NewArchiver(archiveDir, "1h")
			if err != nil {
				t.Fatal(err)
			}
			src := filepath.Join(tmp, "scan.pdf")
			if err := os.WriteFile(src, []byte("document"), 0644); err != nil {
				t.Fatal(err)
			}
			path, ref, err := IngestDirectory(openFile(t, src), "scan.pdf", ingestDir)
			if err != nil {
				t.Fatal(err)
			}
			if err := tt.change(path); err != nil {
				t.Fatal(err)
			}
			a.archiveFile(path, ref)
			if _, err := os.Stat(path); os.IsNotExist(err) != tt.archived {
				t.Errorf("file in the ingest directory: %v, want archived = %v", err, tt.archived)
			}
		})
	}
}

// A new file can have the name and the content of an earlier one, whose delay ends while the
// new one is copied. Paperless must have the whole delay to see it.
func TestArchiver_KeepsNewDelivery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "invoice.pdf")
	a, err := NewArchiver(t.TempDir(), "20ms")
	if err != nil {
		t.Fatal(err)
	}
	moves := make(chan struct{}, 10)
	a.move = func(_ string, _ fileops.Ref, dst string) (string, error) {
		moves <- struct{}{}
		return dst, nil
	}
	deliver := func() (string, fileops.Ref, error) {
		return path, fileops.Ref{}, os.WriteFile(path, []byte("data"), 0644)
	}
	if err := a.Deliver(deliver); err != nil {
		t.Fatal(err)
	}
	if err := a.Deliver(func() (string, fileops.Ref, error) {
		a.delay = time.Hour // for the new one
		_, _, err := deliver()
		time.Sleep(100 * time.Millisecond) // the first delay ends
		return path, fileops.Ref{}, err
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-moves:
		t.Error("the new file was archived at the end of the earlier delay")
	case <-time.After(50 * time.Millisecond):
	}
	a.Close()
	if err := a.Deliver(func() (string, fileops.Ref, error) { return "", fileops.Ref{}, os.ErrPermission }); !errors.Is(err, os.ErrPermission) || len(a.pending) != 0 {
		t.Errorf("Deliver = %v with %d scheduled, want the error and none", err, len(a.pending))
	}
}

// The later one of two files with the same name must also be scheduled last, or the delay of
// the earlier one would replace its delay.
func TestArchiver_DeliversOneAtATime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "invoice.pdf")
	a, err := NewArchiver(t.TempDir(), "1h")
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	var second sync.WaitGroup
	if err := a.Deliver(func() (string, fileops.Ref, error) {
		second.Go(func() {
			if err := a.Deliver(func() (string, fileops.Ref, error) {
				a.mu.Lock()
				defer a.mu.Unlock()
				if a.pending[path] == nil {
					t.Error("the second file is copied before the first one is scheduled")
				}
				order = append(order, "second")
				return path, fileops.Ref{}, nil
			}); err != nil {
				t.Error(err)
			}
		})
		time.Sleep(50 * time.Millisecond) // for the second one to go first if it can
		a.mu.Lock()
		defer a.mu.Unlock()
		order = append(order, "first")
		return path, fileops.Ref{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	second.Wait()
	if len(order) != 2 || order[0] != "first" {
		t.Errorf("order = %v, want the first file first", order)
	}
	a.Close()
}
