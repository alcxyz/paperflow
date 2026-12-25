package watcher

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/alcxyz/paperflow/internal/config"
	"github.com/alcxyz/paperflow/internal/fileops"
	"github.com/alcxyz/paperflow/internal/ingest"
	"github.com/alcxyz/paperflow/internal/notify"
	"github.com/alcxyz/paperflow/internal/organizer"

	"github.com/fsnotify/fsnotify"
)

// retryDelay is the wait after the first failed API check. It grows with each
// attempt.
var retryDelay = 5 * time.Second

const (
	defaultSettleDelay = 2 * time.Second
	// defaultRootCheckInterval is how often Run checks that it still watches
	// the directory at WatchDir. Not every way of losing it causes an event.
	// On Windows a rename never does.
	defaultRootCheckInterval = time.Minute
	// defaultInUseRetry is the wait before trying again to move a file that
	// another program has open or was changing. That may cause no event later.
	defaultInUseRetry = 30 * time.Second
)

// Watcher monitors a directory for new files and processes them.
type Watcher struct {
	config    *config.Config
	watchDir  string
	organizer *organizer.Organizer
	notifier  *notify.Notifier
	archiver  *ingest.Archiver

	// signals ends Run when it receives a signal.
	signals chan os.Signal

	settleDelay       time.Duration
	rootCheckInterval time.Duration
	inUseRetry        time.Duration

	// root identifies the directory that Run watches.
	root fs.FileInfo
	// existing describes the entries of watchDir when Run started, by name.
	existing map[string]fs.FileInfo

	mu      sync.Mutex
	pending map[string]*pendingEvent
	closed  bool // no more files are scheduled
	// active counts running handleEvent calls. It only grows from the event
	// loop or, with mu held, from a pending timer.
	active sync.WaitGroup
}

type pendingEvent struct {
	timer *time.Timer
}

// NewWatcher creates a Watcher with the given config.
func NewWatcher(cfg *config.Config) (*Watcher, error) {
	settleDelay := defaultSettleDelay
	if cfg.SettleDelay != "" {
		parsed, err := time.ParseDuration(cfg.SettleDelay)
		if err != nil {
			return nil, fmt.Errorf("parsing settle_delay %q: %w", cfg.SettleDelay, err)
		}
		if parsed < 0 {
			return nil, fmt.Errorf("settle_delay must not be negative: %s", cfg.SettleDelay)
		}
		settleDelay = parsed
	}

	archiver, err := ingest.NewArchiver(cfg.IngestArchiveDir, cfg.IngestArchiveAfter)
	if err != nil {
		return nil, fmt.Errorf("creating archiver: %w", err)
	}
	ingester, err := ingest.New(cfg, archiver)
	if err != nil {
		return nil, err
	}
	return &Watcher{
		config:            cfg,
		watchDir:          filepath.Clean(cfg.WatchDir),
		organizer:         organizer.NewOrganizer(cfg, ingester),
		notifier:          notify.NewNotifier(cfg),
		archiver:          archiver,
		signals:           make(chan os.Signal, 1),
		settleDelay:       settleDelay,
		rootCheckInterval: defaultRootCheckInterval,
		inUseRetry:        defaultInUseRetry,
		pending:           make(map[string]*pendingEvent),
	}, nil
}

// Run starts watching cfg.WatchDir for Create, Rename, and Write events.
// It blocks until SIGINT or SIGTERM is received, or returns an error when the
// directory can no longer be watched. Files being processed are finished
// first; a second signal ends the process without waiting for them.
func (w *Watcher) Run() error {
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	defer func() { _ = fsw.Close() }()

	// List the directory before watching it, so a file added in between is
	// not mistaken for one that was already there.
	w.root, err = statDir(w.watchDir)
	if err == nil {
		w.existing, err = listDir(w.watchDir)
	}
	if err == nil {
		err = fsw.Add(w.watchDir)
	}
	if err != nil {
		w.notifier.SendOnce("watch", []string{w.watchDir}, "Failed to start", fmt.Sprintf("Cannot watch %s: %v", w.watchDir, err))
		return fmt.Errorf("watching %s: %w", w.watchDir, err)
	}
	w.notifier.Resolve("watch")

	// Verify Paperless API authentication on startup.
	if w.config.Ingest == config.IngestAPI {
		checked := make(chan error, 1)
		go func() { checked <- w.checkAPI() }()
		select {
		case err := <-checked:
			if err != nil {
				return err
			}
		case <-w.signals: // from Stop
			log.Println("shutting down...")
			return nil
		}
		w.notifier.Resolve("api")
		log.Printf("Paperless API authenticated successfully")
	}

	log.Printf("watching %s", w.watchDir)

	// Send startup notification.
	mode := w.config.Ingest
	if mode == config.IngestNone {
		mode = "sort only"
	}
	w.notifier.Send("Started", fmt.Sprintf("Watching %s (%s)", w.watchDir, mode))

	signal.Notify(w.signals, syscall.SIGINT, syscall.SIGTERM)

	rootCheck := time.NewTicker(w.rootCheckInterval)
	defer rootCheck.Stop()
	rootLost := func() bool { return w.rootReplaced() || len(fsw.WatchList()) == 0 }

	err = w.loop(fsw.Events, fsw.Errors, w.signals, rootCheck.C, rootLost)
	signal.Stop(w.signals)
	if err != nil {
		log.Printf("stopping: %v", err)
		w.notifier.Send("Stopped watching", err.Error())
	}
	w.shutdown()
	return err
}

// checkAPI verifies the Paperless API connection and token, with a few attempts.
func (w *Watcher) checkAPI() error {
	const maxRetries = 3
	var lastErr error
	for attempt := 1; attempt <= maxRetries; attempt++ {
		log.Printf("checking Paperless API connection (attempt %d/%d)...", attempt, maxRetries)
		lastErr = ingest.CheckAPI(w.config.PaperlessURL, w.config.Token)
		if lastErr == nil {
			return nil
		}
		if attempt == 1 {
			w.notifier.SendOnce("api", []string{w.config.PaperlessURL, w.config.Token}, "Startup issue", fmt.Sprintf("API auth failed, retrying: %v", lastErr))
		}
		if attempt < maxRetries {
			time.Sleep(time.Duration(attempt) * retryDelay)
		}
	}
	return fmt.Errorf("paperless API check failed after %d attempts: %w", maxRetries, lastErr)
}

// Stop makes Run finish as it does after SIGTERM. It does not wait for that.
func (w *Watcher) Stop() {
	select {
	case w.signals <- syscall.SIGTERM:
	default: // already stopping
	}
}

// loop handles events until a signal arrives (nil) or the watched directory is
// lost (an error).
func (w *Watcher) loop(events <-chan fsnotify.Event, errs <-chan error, sigCh <-chan os.Signal, rootCheck <-chan time.Time, rootLost func() bool) error {
	errRootLost := fmt.Errorf("%s was removed, renamed or unmounted: restore it and restart paperflow", w.watchDir)
	for {
		select {
		case event, ok := <-events:
			if !ok {
				return errors.New("file watcher closed unexpectedly")
			}
			// The watch ends when the directory itself is removed or renamed,
			// even if a directory with the same name exists again by now.
			if event.Name == w.watchDir && event.Op&(fsnotify.Remove|fsnotify.Rename) != 0 {
				return errRootLost
			}
			if event.Op&(fsnotify.Create|fsnotify.Rename|fsnotify.Write) == 0 {
				continue
			}
			w.scheduleEvent(event.Name)

		case err, ok := <-errs:
			if !ok {
				return errors.New("file watcher closed unexpectedly")
			}
			log.Printf("watcher error: %v", err)
			if errors.Is(err, fsnotify.ErrEventOverflow) {
				w.reconcile()
			}

		case <-rootCheck:
			if rootLost() {
				return errRootLost
			}

		case sig := <-sigCh:
			log.Printf("received %s, shutting down", sig)
			return nil
		}
	}
}

// shutdown drops files that are still settling, waits for those being
// processed, and then flushes the archive and notifications they add to.
func (w *Watcher) shutdown() {
	w.cancelPending()
	w.active.Wait()
	w.archiver.Close()
	w.notifier.Close()
}

// reconcile schedules the files in the watched directory after events were
// lost. Files that were already there when Run started and have not changed
// since stay where they are, as they do without an overflow.
func (w *Watcher) reconcile() {
	if w.rootReplaced() {
		return // the next check stops Run
	}
	entries, err := listDir(w.watchDir)
	if err != nil {
		log.Printf("rescanning %s: %v", w.watchDir, err)
		return
	}
	log.Printf("events were lost, rescanning %s", w.watchDir)
	for name, info := range entries {
		old, ok := w.existing[name]
		if ok && old.Size() == info.Size() && old.ModTime().Equal(info.ModTime()) {
			continue
		}
		w.scheduleEvent(filepath.Join(w.watchDir, name))
	}
}

// rootReplaced reports whether watchDir no longer names the directory that Run
// started to watch.
func (w *Watcher) rootReplaced() bool {
	if w.root == nil {
		return false
	}
	info, err := os.Stat(w.watchDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("checking %s: %v", w.watchDir, err)
		return false
	}
	return err != nil || !os.SameFile(info, w.root)
}

// statDir describes dir, including the identity that os.SameFile compares. On
// Windows, os.Stat leaves reading the identity to the first comparison, by which
// time another directory can have the same name.
func statDir(dir string) (fs.FileInfo, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, info) {
		return nil, fmt.Errorf("cannot identify %s", dir)
	}
	return info, nil
}

// listDir describes the regular files in dir by name.
func listDir(dir string) (map[string]fs.FileInfo, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	files := make(map[string]fs.FileInfo)
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue // Removed since the directory was read.
		}
		files[entry.Name()] = info
	}
	return files, nil
}

func (w *Watcher) scheduleEvent(path string) {
	if w.settleDelay == 0 {
		w.active.Go(func() { w.handleEvent(path) })
		return
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	if pending, ok := w.pending[path]; ok {
		pending.timer.Stop()
	}
	w.startTimer(path, w.settleDelay)
}

// retryLater schedules path again after another program kept it from being
// moved, unless a new event has already done so.
func (w *Watcher) retryLater(path string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.pending[path]; !ok && !w.closed {
		w.startTimer(path, w.inUseRetry)
	}
}

// startTimer handles path after delay. The caller holds mu.
func (w *Watcher) startTimer(path string, delay time.Duration) {
	pending := &pendingEvent{}
	pending.timer = time.AfterFunc(delay, func() {
		w.mu.Lock()
		if w.pending[path] != pending {
			w.mu.Unlock()
			return
		}
		delete(w.pending, path)
		w.active.Add(1)
		w.mu.Unlock()
		defer w.active.Done()

		w.handleEvent(path)
	})
	w.pending[path] = pending
}

func (w *Watcher) cancelPending() {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.closed = true
	for path, pending := range w.pending {
		pending.timer.Stop()
		delete(w.pending, path)
	}
}

// handleEvent processes a single file event.
func (w *Watcher) handleEvent(path string) {
	// Only process files at the root of WatchDir (not in subdirectories).
	if filepath.Dir(path) != w.watchDir {
		return
	}

	filename := filepath.Base(path)

	// Skip dotfiles.
	if strings.HasPrefix(filename, ".") {
		return
	}

	// Skip excluded patterns.
	for _, pattern := range w.config.Exclude.Patterns {
		if matched, _ := filepath.Match(pattern, filename); matched {
			log.Printf("skipping excluded file: %s", filename)
			return
		}
	}

	// An event or a settling file can outlive the directory it was for.
	if w.rootReplaced() {
		log.Printf("skipping %s: %s is no longer the watched directory", filename, w.watchDir)
		return
	}

	// Check file exists (may have been moved by a prior event).
	info, err := os.Lstat(path)
	if err != nil {
		return
	}
	// Admit only regular files, without following symbolic links.
	if !info.Mode().IsRegular() {
		return
	}
	if info.Size() == 0 {
		log.Printf("skipping empty file: %s", filename)
		return
	}

	result, err := w.organizer.ProcessFile(path)
	if errors.Is(err, fileops.ErrInUse) {
		log.Printf("%s is in use by another program, trying again in %s", filename, w.inUseRetry)
		w.retryLater(path)
		return
	}
	if errors.Is(err, fileops.ErrChanged) {
		log.Printf("%s changed while it was moved, trying again in %s", filename, w.inUseRetry)
		w.retryLater(path)
		return
	}
	if err != nil {
		log.Printf("error processing %s: %v", filename, err)
		return
	}
	w.notifier.Notify(result)
}
