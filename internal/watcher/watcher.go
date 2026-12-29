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

// Replaced in tests.
var (
	statRoot = os.Stat
	lstat    = (*os.Root).Lstat
	stat     = fileops.Describe
	named    = func() {}     // called between reading the names of files and examining them
	listed   = func() {}     // called between listing the directory and watching it
	watching = func(bool) {} // called right before (true) and after the watch is added
)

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
	// eventDir is the path that events have for watchDir.
	eventDir string
	// existing describes the entries of watchDir when Run started, by name.
	existing map[string]fs.FileInfo

	mu sync.Mutex
	// placed describes the files that got the error ErrPlaced, by name. They are not tried
	// again until they change.
	placed  map[string]fs.FileInfo
	pending map[string]*pendingEvent
	closed  bool // no more files are scheduled
	// active counts running handleEvent calls. It only grows from the event
	// loop or, with mu held, from a pending timer.
	active sync.WaitGroup
}

type pendingEvent struct {
	timer *time.Timer // nil until the file has been described
}

func (p *pendingEvent) stop() {
	if p.timer != nil {
		p.timer.Stop()
	}
}

// errSuperseded reports that a file has a newer event than the one it is processed for.
var errSuperseded = errors.New("a newer event has arrived")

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
	w := &Watcher{
		config:            cfg,
		watchDir:          filepath.Clean(cfg.WatchDir),
		eventDir:          filepath.Clean(cfg.WatchDir),
		organizer:         organizer.NewOrganizer(cfg, ingester),
		notifier:          notify.NewNotifier(cfg),
		archiver:          archiver,
		signals:           make(chan os.Signal, 1),
		settleDelay:       settleDelay,
		rootCheckInterval: defaultRootCheckInterval,
		inUseRetry:        max(defaultInUseRetry, settleDelay),
		pending:           make(map[string]*pendingEvent),
		placed:            make(map[string]fs.FileInfo),
	}
	w.organizer.CheckDir = w.checkDir
	w.organizer.CheckFile = w.checkSettled
	return w, nil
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
	w.root, err = fileops.StatDir(w.watchDir)
	if err == nil {
		w.existing, err = w.listDir()
	}
	if err == nil {
		listed()
		err = w.watch(fsw)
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

// watch starts to watch the directory that was listed, and returns an error if another
// one has taken its place.
func (w *Watcher) watch(fsw *fsnotify.Watcher) error {
	dir, err := os.Open(w.watchDir)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	info, err := dir.Stat()
	if err != nil {
		return err
	}
	if err := w.checkDir(info); err != nil {
		return err
	}
	watching(true)
	w.eventDir, err = addWatch(fsw, dir, w.watchDir)
	watching(false)
	if err != nil {
		return err
	}
	return w.checkRoot()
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
			if name, ok := strings.CutPrefix(event.Name, w.eventDir); ok {
				event.Name = w.watchDir + name
			}
			// The watch ends when the directory itself is removed or renamed,
			// even if a directory with the same name exists again by now.
			if event.Name == w.watchDir && event.Op&(fsnotify.Remove|fsnotify.Rename) != 0 {
				return errRootLost
			}
			if event.Op&(fsnotify.Create|fsnotify.Rename|fsnotify.Write) == 0 {
				continue
			}
			if event.Has(fsnotify.Create) {
				w.mu.Lock()
				delete(w.placed, filepath.Base(event.Name)) // another file, which can look the same
				w.mu.Unlock()
			}
			w.scheduleEvent(event.Name)

		case err, ok := <-errs:
			if !ok {
				return errors.New("file watcher closed unexpectedly")
			}
			log.Printf("watcher error: %v", err)
			if errors.Is(err, fsnotify.ErrEventOverflow) {
				log.Printf("events were lost, rescanning %s", w.watchDir)
				w.rescan()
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
// processed, and then ends archiving and sends the notifications they add to.
func (w *Watcher) shutdown() {
	w.cancelPending()
	w.active.Wait()
	w.archiver.Close()
	w.notifier.Close()
}

// rescan schedules the files in the watched directory after events were lost.
// Files that were already there when Run started and have not changed since stay
// where they are, as they do without an overflow.
func (w *Watcher) rescan() {
	if w.rootReplaced() {
		return // the next check stops Run
	}
	entries, err := w.listDir()
	if err != nil {
		log.Printf("rescanning %s: %v", w.watchDir, err)
		return
	}
	for name, info := range entries {
		old, ok := w.existing[name]
		if ok && (old == nil || info == nil || old.Size() == info.Size() && old.ModTime().Equal(info.ModTime())) {
			continue // unchanged, or not known to have changed
		}
		w.scheduleEvent(filepath.Join(w.watchDir, name))
	}
}

// rootReplaced reports whether watchDir no longer names the directory that Run
// started to watch.
func (w *Watcher) rootReplaced() bool {
	err := w.checkRoot()
	if errors.Is(err, fileops.ErrDirUnknown) {
		log.Print(err)
		return false
	}
	return err != nil
}

// checkRoot returns an error unless watchDir still names the directory that Run
// started to watch: fileops.ErrDirUnknown if it could not be examined.
func (w *Watcher) checkRoot() error {
	if w.root == nil {
		return nil
	}
	info, err := statRoot(w.watchDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w %s: %w", fileops.ErrDirUnknown, w.watchDir, err)
	}
	if err != nil {
		return w.errReplaced()
	}
	return w.checkDir(info)
}

// checkDir returns an error unless dir is the directory that Run started to watch.
func (w *Watcher) checkDir(dir fs.FileInfo) error {
	if w.root != nil && !os.SameFile(dir, w.root) {
		return w.errReplaced()
	}
	return nil
}

func (w *Watcher) errReplaced() error {
	return fmt.Errorf("%s is no longer the watched directory", w.watchDir)
}

// listDir describes the regular files in the watched directory by name. The
// description is nil if the file could not be examined.
//
// Another directory can take its place meanwhile. The names and descriptions are
// therefore read from one open directory, which must be the watched one: a
// description from another one would make a file look changed.
func (w *Watcher) listDir() (map[string]fs.FileInfo, error) {
	dir, err := os.OpenRoot(w.watchDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	info, err := dir.Stat(".")
	if err != nil {
		return nil, err
	}
	if err := w.checkDir(info); err != nil {
		return nil, err
	}
	self, err := dir.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = self.Close() }()
	// ReadDir would also examine each file, and fail if it cannot examine one.
	names, err := self.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	named()
	files := make(map[string]fs.FileInfo)
	for _, name := range names {
		info, err := lstat(dir, name)
		if err != nil {
			log.Printf("listing %s: %v", w.watchDir, err)
			files[name] = nil
		} else if info.Mode().IsRegular() {
			files[name] = info
		}
	}
	return files, nil
}

func (w *Watcher) scheduleEvent(path string) {
	if w.settleDelay == 0 {
		w.active.Go(func() { w.handleEvent(path) })
		return
	}

	// Describing the file can take long. The event counts from now on.
	next := &pendingEvent{}
	w.mu.Lock()
	if pending, ok := w.pending[path]; ok {
		pending.stop()
	}
	w.pending[path] = next
	w.mu.Unlock()

	seen := describe(path)
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.closed {
		w.startTimer(path, seen, w.settleDelay)
	}
}

// checkSettled returns errSuperseded if a newer event has started the delay for path again.
// What is there now can be another file that looks the same, and is processed after that.
func (w *Watcher) checkSettled(path string) error {
	if w.settleDelay == 0 {
		return nil // only a retry can be pending, which an event does not wait for
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.pending[path]; ok {
		return errSuperseded
	}
	return nil
}

// retryLater schedules path again after another program kept it from being
// moved, unless a new event has already done so.
func (w *Watcher) retryLater(path string) {
	w.retryAfter(path, w.inUseRetry)
}

func (w *Watcher) retryAfter(path string, delay time.Duration) {
	seen := describe(path)
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.pending[path]; !ok && !w.closed {
		w.startTimer(path, seen, delay)
	}
}

// describe returns nil if there is no description of the file.
func describe(path string) fs.FileInfo {
	info, err := stat(path)
	if err != nil {
		return nil
	}
	return info
}

// startTimer handles path after delay if it is still as seen then. Another file can have
// taken the name since, or the file can have been changed, and the event for that can come
// at any time. The caller holds mu.
func (w *Watcher) startTimer(path string, seen fs.FileInfo, delay time.Duration) {
	pending := &pendingEvent{}
	pending.timer = time.AfterFunc(delay, func() {
		w.mu.Lock()
		if w.closed || w.pending[path] != pending {
			w.mu.Unlock()
			return
		}
		delete(w.pending, path)
		w.active.Add(1)
		w.mu.Unlock()
		defer w.active.Done()

		w.handle(path, func(info fs.FileInfo) bool {
			return w.settleDelay == 0 || seen != nil && fileops.Unchanged(info, seen)
		})
	})
	w.pending[path] = pending
}

func (w *Watcher) cancelPending() {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.closed = true
	for _, pending := range w.pending {
		pending.stop() // and stays, for checkSettled
	}
}

// handleEvent processes a single file event without a settle delay.
func (w *Watcher) handleEvent(path string) {
	w.handle(path, func(fs.FileInfo) bool { return true })
}

// handle processes the file at path if settled returns true for its description. No other
// file is processed, whatever is at path by then.
func (w *Watcher) handle(path string, settled func(fs.FileInfo) bool) {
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
	if err := w.checkRoot(); errors.Is(err, fileops.ErrDirUnknown) {
		log.Printf("%v, trying %s again in %s", err, filename, w.inUseRetry)
		w.retryLater(path)
		return
	} else if err != nil {
		log.Printf("skipping %s: %v", filename, err)
		return
	}

	info, err := fileops.Describe(path)
	if errors.Is(err, fs.ErrNotExist) {
		return // moved by a prior event
	}
	if err != nil {
		log.Printf("%v, trying again in %s", err, w.inUseRetry)
		w.retryLater(path)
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

	w.mu.Lock()
	placed := w.placed[filename]
	w.mu.Unlock()
	if placed != nil && fileops.Unchanged(info, placed) {
		log.Printf("skipping %s: an earlier attempt left it in place", filename)
		return
	}
	if !settled(info) {
		w.retryAfter(path, w.settleDelay)
		return
	}

	result, err := w.organizer.ProcessDescribed(path, info)
	if errors.Is(err, errSuperseded) {
		log.Printf("%s has a new event, waiting until it settles", filename)
		return
	}
	if errors.Is(err, fileops.ErrInUse) {
		log.Printf("%s is in use by another program, trying again in %s", filename, w.inUseRetry)
		w.retryLater(path)
		return
	}
	if errors.Is(err, fileops.ErrDirUnknown) {
		log.Printf("%v, trying %s again in %s", err, filename, w.inUseRetry)
		w.retryLater(path)
		return
	}
	if errors.Is(err, fileops.ErrChanged) {
		log.Printf("%s changed while it was moved, trying again in %s", filename, w.inUseRetry)
		w.retryLater(path)
		return
	}
	if errors.Is(err, fileops.ErrPlaced) {
		log.Printf("%s was not ingested: %v", filename, err)
		w.mu.Lock()
		w.placed[filename] = info
		w.mu.Unlock()
		w.notifier.Send("Not ingested", fmt.Sprintf("The sorted copy of %s was changed at once, or could not be checked or written to disk. The original stays in %s.", filename, w.watchDir))
		return
	}
	if err != nil {
		log.Printf("error processing %s: %v", filename, err)
		return
	}
	w.notifier.Notify(result)
}
