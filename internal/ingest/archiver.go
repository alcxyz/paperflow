package ingest

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/alcxyz/paperflow/internal/fileops"
)

// inUseRetry is the shortest wait before a file is archived again that another
// program was using. A longer delay applies here too: the file can be a new one
// by then, which Paperless has yet to pick up.
const inUseRetry = 10 * time.Second

// Archiver moves files from the ingest directory to an archive directory
// after a configurable delay. This prevents Paperless-ngx from re-ingesting
// files if it restarts and re-scans its consume directory.
type Archiver struct {
	archiveDir string
	delay      time.Duration
	retry      time.Duration
	move       func(src string, ref fileops.Ref, dst string) (string, error)

	mu      sync.Mutex
	pending map[string]*archival
	closed  bool
	// active counts timers that have ended and their archiveFile calls. Timers add to it with
	// mu held.
	active sync.WaitGroup

	// delivering is held while a file is copied to the ingest directory and scheduled, and
	// while one is archived. Otherwise the end of an earlier delay could archive a new file
	// with the same name and content before Paperless has seen it, or the earlier one of two
	// files with the same name could be scheduled last, in place of the other.
	delivering sync.Mutex
}

// archival is a document that waits for its delay.
type archival struct {
	timer *time.Timer
}

// NewArchiver creates an Archiver. If archiveDir is empty, it returns nil
// (feature disabled); a nil Archiver's methods are no-ops.
func NewArchiver(archiveDir string, delayStr string) (*Archiver, error) {
	if archiveDir == "" {
		return nil, nil
	}
	delay, err := time.ParseDuration(delayStr)
	if err != nil {
		return nil, fmt.Errorf("parsing ingest_archive_after %q: %w", delayStr, err)
	}
	return &Archiver{
		archiveDir: archiveDir,
		delay:      delay,
		retry:      max(delay, inUseRetry),
		move:       fileops.MoveRef,
		pending:    make(map[string]*archival),
	}, nil
}

// Deliver calls copyFile, which makes a file with fileops.Copy, and schedules that file.
func (a *Archiver) Deliver(copyFile func() (string, fileops.Ref, error)) error {
	if a != nil {
		a.delivering.Lock()
		defer a.delivering.Unlock()
	}
	path, ref, err := copyFile()
	if err != nil {
		return err
	}
	a.Schedule(path, ref)
	return nil
}

// Schedule queues a file that was made by fileops.Copy for archival after the
// configured delay.
func (a *Archiver) Schedule(ingestPath string, ref fileops.Ref) {
	if a == nil {
		return
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	if prev, ok := a.pending[ingestPath]; ok {
		prev.timer.Stop()
	}
	a.startTimer(ingestPath, ref, a.delay)
	log.Printf("archive scheduled for %s in %s", filepath.Base(ingestPath), a.delay)
}

// startTimer archives the file after delay. The caller holds mu.
func (a *Archiver) startTimer(ingestPath string, ref fileops.Ref, delay time.Duration) {
	next := &archival{}
	next.timer = time.AfterFunc(delay, func() {
		a.mu.Lock()
		if a.pending[ingestPath] != next {
			a.mu.Unlock()
			return
		}
		a.active.Add(1)
		a.mu.Unlock()
		defer a.active.Done()

		a.delivering.Lock()
		defer a.delivering.Unlock()
		// A new file can have been scheduled, or the Archiver closed, since.
		a.mu.Lock()
		due := a.pending[ingestPath] == next
		if due {
			delete(a.pending, ingestPath)
		}
		a.mu.Unlock()
		if due {
			a.archiveFile(ingestPath, ref)
		}
	})
	a.pending[ingestPath] = next
}

// retryLater schedules the file again, unless it is already scheduled or the
// Archiver is closed. It reports whether it did.
func (a *Archiver) retryLater(ingestPath string, ref fileops.Ref) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.pending[ingestPath]; ok || a.closed {
		return false
	}
	a.startTimer(ingestPath, ref, a.retry)
	return true
}

// Close waits for archiving that is already running (for graceful shutdown). Files whose
// delay has not ended stay in the ingest directory: Paperless may not have seen them yet,
// and would never ingest them from the archive. Nothing may be scheduled after it.
func (a *Archiver) Close() {
	if a == nil {
		return
	}

	a.mu.Lock()
	pending := a.pending
	a.pending = make(map[string]*archival)
	a.closed = true
	a.mu.Unlock()

	for path, next := range pending {
		next.timer.Stop()
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			log.Printf("archive: leaving %s for Paperless, because paperflow stops before it is archived", path)
		}
	}
	a.active.Wait()
}

// archiveFile moves a single file, which was made by fileops.Copy, from the
// ingest dir to the archive dir. Another file can have its name by now.
func (a *Archiver) archiveFile(ingestPath string, ref fileops.Ref) {
	filename := filepath.Base(ingestPath)

	// File may already be consumed by Paperless.
	if _, err := os.Stat(ingestPath); os.IsNotExist(err) {
		log.Printf("archive: %s already consumed, skipping", filename)
		return
	}

	if err := os.MkdirAll(a.archiveDir, 0755); err != nil {
		log.Printf("archive: failed to create dir %s: %v", a.archiveDir, err)
		return
	}

	ts := time.Now().Format("20060102-150405")
	archiveName := fmt.Sprintf("%s_%s", ts, filename)
	destPath := filepath.Join(a.archiveDir, archiveName)
	destPath, err := a.move(ingestPath, ref, destPath)
	if (errors.Is(err, fileops.ErrInUse) || errors.Is(err, fileops.ErrChanged)) && a.retryLater(ingestPath, ref) {
		log.Printf("archive: %s is in use by another program, trying again in %s", filename, a.retry)
		return
	}
	if errors.Is(err, fileops.ErrMoved) {
		log.Printf("archive: leaving %s for Paperless: %v", filename, err)
		return
	}
	if err != nil {
		log.Printf("archive: failed to move %s: %v", filename, err)
		return
	}

	log.Printf("archived %s -> %s", filename, destPath)
}
