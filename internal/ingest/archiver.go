package ingest

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/alcxyz/paperflow/internal/fileops"
)

// Archiver moves files from the ingest directory to an archive directory
// after a configurable delay. This prevents Paperless-ngx from re-ingesting
// files if it restarts and re-scans its consume directory.
type Archiver struct {
	archiveDir string
	delay      time.Duration
	move       func(src, dst string) (string, error)

	mu      sync.Mutex
	pending map[string]*time.Timer
	// active counts running archiveFile calls. Timers add to it with mu held.
	active sync.WaitGroup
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
		move:       fileops.Move,
		pending:    make(map[string]*time.Timer),
	}, nil
}

// Schedule queues a file for archival after the configured delay.
func (a *Archiver) Schedule(ingestPath string) {
	if a == nil {
		return
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	if prev, ok := a.pending[ingestPath]; ok {
		prev.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(a.delay, func() {
		a.mu.Lock()
		if a.pending[ingestPath] != timer {
			a.mu.Unlock()
			return
		}
		delete(a.pending, ingestPath)
		a.active.Add(1)
		a.mu.Unlock()
		defer a.active.Done()

		a.archiveFile(ingestPath)
	})
	a.pending[ingestPath] = timer
	log.Printf("archive scheduled for %s in %s", filepath.Base(ingestPath), a.delay)
}

// Close archives all pending files immediately and waits for archiving that is
// already running (for graceful shutdown). Nothing may be scheduled after it.
func (a *Archiver) Close() {
	if a == nil {
		return
	}

	a.mu.Lock()
	pending := a.pending
	a.pending = make(map[string]*time.Timer)
	a.mu.Unlock()

	for path, timer := range pending {
		timer.Stop()
		a.archiveFile(path)
	}
	a.active.Wait()
}

// archiveFile moves a single file from the ingest dir to the archive dir.
func (a *Archiver) archiveFile(ingestPath string) {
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
	destPath, err := a.move(ingestPath, destPath)
	if err != nil {
		log.Printf("archive: failed to move %s: %v", filename, err)
		return
	}

	log.Printf("archived %s -> %s", filename, destPath)
}
