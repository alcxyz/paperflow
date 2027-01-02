package watcher

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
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
	statRoot = fileops.StatDir
	lstat    = (*os.Root).Lstat
	newWatch = fsnotify.NewWatcher
	stat     = fileops.Describe
	isListed = fileops.IsListed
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
	// existing describes the entries of watchDir when Run started, by name, without those that
	// were seen to be gone since. Only the event loop uses it once that runs.
	existing map[string]fs.FileInfo

	mu sync.Mutex
	// placed has the files that are still there although they have a sorted copy, by name.
	// They are not tried again until their content changes or they are added again.
	placed map[string]placedFile
	// copies counts the moves that have copied a document and may still touch its original, by
	// checksum, and moved reports that one has ended. lost counts the originals that can still
	// be there, but nobody knows at which name. See hasCopy.
	copies  map[fileops.Sum]int
	moved   *sync.Cond
	lost    map[fileops.Sum]int
	pending map[string]*pendingEvent
	// running has the attempts that may still move the file at a path. There is only one
	// at a time for each path: two of them could take the same file, or one of them a file
	// that the other one is for.
	running map[string]*attempt
	closed  bool // no more files are scheduled
	// examining is whether an event has arrived, but not yet which file it is for.
	examining bool
	// active counts attempts, also while they ingest. It only grows with mu held.
	active sync.WaitGroup

	// rescanDue is whether events were lost and not every file could be examined since, and
	// rewatchDue whether the watch may have ended. Only the event loop uses them.
	rescanDue, rewatchDue bool
	// otherName asks the event loop for a rescan, because an event was for a file that the
	// directory lists under another name.
	otherName chan struct{}
}

// placedFile has one of the two.
type placedFile struct {
	// info describes a file that got the error ErrPlaced. Paperflow did not touch it, so a
	// change shows in that, and a Create event is for another file.
	info fs.FileInfo
	left *fileops.Left // see hasCopy
}

type pendingEvent struct {
	timer *time.Timer // nil until the file has been described
	seen  fs.FileInfo // the file when the delay started
	due   bool        // the delay has ended, but an earlier attempt is still running
	// look is whether there was no event, but a rescan came across the path. That says
	// nothing about the file, so it must not end an attempt: a rescan that is repeated could
	// otherwise keep a large file from ever being copied.
	look bool
}

// attempt is a call of handle.
type attempt struct {
	created bool        // a file was created at the path since it started
	seen    fs.FileInfo // the file when its delay started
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
		running:           make(map[string]*attempt),
		placed:            make(map[string]placedFile),
		copies:            make(map[fileops.Sum]int),
		lost:              make(map[fileops.Sum]int),
		otherName:         make(chan struct{}, 1),
	}
	w.moved = sync.NewCond(&w.mu)
	w.organizer.CheckDir = w.checkDir
	w.organizer.CheckFile = w.checkSettled
	w.organizer.Copied = w.copied
	w.organizer.Moved = func(path string) { w.finish(path, nil) }
	return w, nil
}

// Run starts watching cfg.WatchDir for Create, Rename, and Write events.
// It blocks until SIGINT or SIGTERM is received, or returns an error when the
// directory can no longer be watched. Files being processed are finished
// first; a second signal ends the process without waiting for them.
func (w *Watcher) Run() error {
	fsw, err := newWatch()
	if err != nil {
		return err
	}
	defer func() { closeWatch(fsw) }()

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
	rootLost := func() bool {
		if w.rootReplaced() {
			return true
		}
		// fsnotify removes a watch that it cannot continue. The directory is still there.
		if len(fsw.WatchList()) == 0 {
			w.rewatchDue = true
		}
		return false
	}

	rewatch := func() (<-chan fsnotify.Event, <-chan error, error) {
		next, err := newWatch()
		if err != nil {
			return nil, nil, err
		}
		if err := w.watch(next); err != nil {
			go closeWatch(next)
			return nil, nil, err
		}
		go closeWatch(fsw)
		fsw = next
		return fsw.Events, fsw.Errors, nil
	}

	err = w.loop(fsw.Events, fsw.Errors, w.signals, rootCheck.C, rootLost, rewatch)
	signal.Stop(w.signals)
	if err != nil {
		log.Printf("stopping: %v", err)
		w.notifier.Send("Stopped watching", err.Error())
	}
	w.shutdown()
	return err
}

// closeWatch ends a watch. On Windows, fsnotify can wait forever for that if it has an error
// to report at the same time.
func closeWatch(fsw *fsnotify.Watcher) {
	closed := make(chan struct{})
	go func() {
		_ = fsw.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(time.Second):
	}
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
	eventDir, err := addWatch(fsw, dir, w.watchDir)
	watching(false)
	if err == nil {
		err = w.checkRoot()
	}
	if err != nil {
		return err
	}
	w.eventDir = eventDir
	return nil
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
// lost (an error). rewatch replaces the watch, and returns its channels.
func (w *Watcher) loop(events <-chan fsnotify.Event, errs <-chan error, sigCh <-chan os.Signal, rootCheck <-chan time.Time, rootLost func() bool, rewatch func() (<-chan fsnotify.Event, <-chan error, error)) error {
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
			if event.Op&(fsnotify.Create|fsnotify.Rename|fsnotify.Write|fsnotify.Remove) == 0 {
				continue
			}
			// What an event says is recorded before anything looks at a file: that can take
			// long, and the delay of an earlier event can end meanwhile.
			if event.Op&(fsnotify.Remove|fsnotify.Rename) != 0 {
				delete(w.existing, filepath.Base(event.Name)) // what has the name now is new
			}
			if event.Has(fsnotify.Create) {
				w.mu.Lock()
				name := filepath.Base(event.Name)
				if w.placed[name].left == nil {
					delete(w.placed, name) // another file, which can look the same
				}
				if running := w.running[event.Name]; running != nil {
					running.created = true
				}
				w.mu.Unlock()
			}
			w.scheduleEvent(event.Name)
			if event.Op&(fsnotify.Remove|fsnotify.Rename) != 0 {
				// Something can be there again. On macOS, this can also be the event for the
				// empty file that paperflow replaces where a name is taken first.
				before := w.remembered()
				if _, err := stat(event.Name); fileops.IsGone(err) {
					w.forgetGone(before, func(name string) bool { return name == filepath.Base(event.Name) })
				}
			}

		case <-w.otherName:
			w.rescanDue = !w.rescan() || w.rescanDue

		case err, ok := <-errs:
			if !ok {
				return errors.New("file watcher closed unexpectedly")
			}
			log.Printf("watcher error: %v", err)
			if errors.Is(err, fsnotify.ErrEventOverflow) {
				log.Printf("events were lost, rescanning %s", w.watchDir)
				w.rescanDue = !w.rescan()
			} else {
				// On Windows, the watch does not report anything after such an error, for
				// example from a server. That waits for the next check, because the server
				// may need time, and so that errors without end do not keep paperflow busy.
				log.Printf("events can be missing, watching %s again within %s", w.watchDir, w.rootCheckInterval)
				w.rewatchDue = true
			}

		case <-rootCheck:
			if rootLost() {
				return errRootLost
			}
			if w.rewatchDue {
				newEvents, newErrs, err := rewatch()
				if err != nil {
					log.Printf("watching %s again: %v, trying again in %s", w.watchDir, err, w.rootCheckInterval)
				} else {
					events, errs = newEvents, newErrs
					w.rewatchDue, w.rescanDue = false, true // for what happened in between
				}
			}
			if w.rescanDue {
				w.rescanDue = !w.rescan()
			}

		case sig := <-sigCh:
			log.Printf("received %s, shutting down", sig)
			return nil
		}
	}
}

// shutdown drops files that are still settling, waits for those that are being processed
// or have settled, and then ends archiving and sends the notifications they add to.
func (w *Watcher) shutdown() {
	w.cancelPending()
	w.active.Wait()
	w.archiver.Close()
	w.notifier.Close()
}

// rescan schedules the files in the watched directory after events were lost.
// Files that were already there when Run started and have not changed since stay
// where they are, as they do without an overflow. It returns false if the directory could
// not be listed, or one of those files not be examined. That is tried again with the next
// check of the directory.
func (w *Watcher) rescan() bool {
	if w.rootReplaced() {
		return false // the next check stops Run, unless the directory is back by then
	}
	before := w.remembered()
	entries, err := w.listDir()
	if err != nil {
		log.Printf("rescanning %s: %v, trying again in %s", w.watchDir, err, w.rootCheckInterval)
		return false
	}
	// What is gone is forgotten: a later file with the name is new.
	gone := func(name string) bool { _, ok := entries[name]; return !ok }
	for name := range w.existing {
		if gone(name) {
			delete(w.existing, name)
		}
	}
	w.forgetGone(before, gone)
	complete := true
	for name, info := range entries {
		old, ok := w.existing[name]
		if ok && old != nil && info == nil {
			complete = false // it can have changed
			continue
		}
		if ok && (old == nil || old.Size() == info.Size() && old.ModTime().Equal(info.ModTime())) {
			continue // unchanged, or not known to have changed
		}
		path := filepath.Join(w.watchDir, name)
		w.mu.Lock()
		waiting := w.pending[path]
		// One that waits for the file as it is now stays: starting its delay again each
		// minute, while another file cannot be examined, could keep it from ever ending. For
		// another one, the delay has to start again, as it would with its event.
		same := waiting != nil && (info == nil || waiting.seen != nil && fileops.Unchanged(info, waiting.seen))
		if !same && !w.closed {
			next := &pendingEvent{seen: info, look: true}
			if waiting != nil {
				waiting.stop()
				next.look = waiting.look
			}
			w.startTimer(path, next, w.settleDelay)
		}
		w.mu.Unlock()
	}
	return complete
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
	if err != nil && !fileops.IsGone(err) {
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
		if fileops.IsGone(err) {
			continue // gone: a later file with that name is a new one
		}
		if err != nil {
			log.Printf("listing %s: %v", w.watchDir, err)
			files[name] = nil
		} else if info.Mode().IsRegular() {
			files[name] = info
		}
	}
	return files, nil
}

// scheduleEvent starts the delay for path again after an event.
func (w *Watcher) scheduleEvent(path string) {
	w.mu.Lock()
	if pending := w.pending[path]; pending != nil {
		pending.stop()
	}
	if w.settleDelay == 0 {
		w.start(path, &pendingEvent{})
		w.mu.Unlock()
		return
	}
	// Examining the file can take long. The event counts from now on, for any file, because
	// path can be another name of it.
	w.pending[path] = &pendingEvent{}
	w.examining = true
	w.mu.Unlock()

	paths := []string{path}
	all := isOtherName(path)
	w.mu.Lock()
	w.examining = false
	if all {
		// Nothing tells which file this is about.
		for other := range w.pending {
			if other != path {
				paths = append(paths, other)
			}
		}
		for other := range w.running {
			if w.pending[other] == nil {
				paths = append(paths, other)
			}
		}
		for _, other := range paths[1:] {
			if pending := w.pending[other]; pending != nil {
				pending.stop()
			}
			w.pending[other] = &pendingEvent{}
		}
	}
	w.mu.Unlock()

	for _, path := range paths {
		seen := describe(path)
		w.mu.Lock()
		if !w.closed {
			w.startTimer(path, &pendingEvent{seen: seen}, w.settleDelay)
		}
		w.mu.Unlock()
	}
}

// isOtherName reports whether path leads to a file that has another name, or can do so.
func isOtherName(path string) bool {
	if hidden(path) {
		return false // like the files of paperflow itself, and never processed
	}
	listed, err := isListed(path)
	if listed && err == nil {
		return false
	}
	if err == nil {
		_, err = stat(path)
	}
	return !fileops.IsGone(err)
}

func hidden(path string) bool { return strings.HasPrefix(filepath.Base(path), ".") }

// checkSettled returns errSuperseded if a newer event has started the delay for path again.
// What is there now can be another file that looks the same, and is processed after that.
func (w *Watcher) checkSettled(path string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	// Without a delay, an event is due at once and only waits for this attempt to end. What is
	// not due then is a retry.
	if event, ok := w.pending[path]; ok && !event.look && (event.due || w.settleDelay != 0) {
		return errSuperseded
	}
	if w.examining {
		// The event can be for this file. Waiting for that could take long, and the file
		// would have to be checked once more after it.
		if w.pending[path] == nil {
			next := &pendingEvent{}
			if running := w.running[path]; running != nil {
				next.seen = running.seen // it still has to look like that
			}
			w.startTimer(path, next, w.settleDelay)
		}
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
		w.startTimer(path, &pendingEvent{seen: seen}, delay)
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

// startTimer handles path after delay if it is still as event.seen then. Another file can have
// taken the name since, or the file can have been changed, and the event for that can come
// at any time. The caller holds mu.
func (w *Watcher) startTimer(path string, event *pendingEvent, delay time.Duration) {
	if delay == 0 {
		w.start(path, event)
		return
	}
	event.timer = time.AfterFunc(delay, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if !w.closed && w.pending[path] == event {
			w.start(path, event)
		}
	})
	w.pending[path] = event
}

// start handles path now, or as soon as the earlier attempt has ended. Until then, the event
// stays pending, so that checkSettled ends that attempt. The caller holds mu.
func (w *Watcher) start(path string, event *pendingEvent) {
	if w.running[path] != nil {
		event.due = true
		w.pending[path] = event
		return
	}
	delete(w.pending, path)
	running := &attempt{seen: event.seen}
	w.running[path] = running
	w.active.Go(func() {
		defer w.finish(path, running)
		w.handle(path, func(info fs.FileInfo) bool {
			return w.settleDelay == 0 || event.seen != nil && fileops.Unchanged(info, event.seen)
		})
	})
}

// copied keeps every file with the checksum sum from being moved until the move of the
// document has ended, and remembers the original if that is still there then.
func (w *Watcher) copied(sum fileops.Sum) (done func(left *fileops.Left)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.copies[sum]++
	return func(left *fileops.Left) {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.copies[sum]--; w.copies[sum] == 0 {
			delete(w.copies, sum)
		}
		if left != nil && left.Path != "" {
			w.placed[filepath.Base(left.Path)] = placedFile{left: left}
		} else if left != nil {
			w.lost[sum]++
		}
		w.moved.Broadcast()
	}
}

// forget is for a file that is gone or has another content. What has its name is new.
func (w *Watcher) forget(name string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.placed, name)
}

// remembered returns what placed has now, for forgetGone.
func (w *Watcher) remembered() map[string]placedFile {
	w.mu.Lock()
	defer w.mu.Unlock()
	return maps.Clone(w.placed)
}

// forgetGone forgets the files that were remembered before a look, and for which gone says
// that the look did not find them. A move can have given one its name back since the look.
// That is then remembered anew, and stays.
func (w *Watcher) forgetGone(before map[string]placedFile, gone func(name string) bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for name, file := range before {
		if gone(name) && w.placed[name] == file {
			delete(w.placed, name)
		}
	}
}

// hasCopy reports whether the file at path, described by info, is one that is remembered as
// placed. For an original that was copied, only the content decides, each time. Neither events
// nor times do: paperflow causes events itself when it gives a file its name back, a program
// that handles new files can set their times, and on Windows a file can change without a trace
// in them.
//
// Nor does the name decide as long as the original can still get another one. A file with the
// content of a document that is being moved waits for the end of that move. If the original
// was lost then, the first file with its content counts as the original.
func (w *Watcher) hasCopy(path string, info fs.FileInfo) (bool, error) {
	name := filepath.Base(path)
	w.mu.Lock()
	unsure := len(w.copies) != 0 || len(w.lost) != 0
	w.mu.Unlock()
	var sum fileops.Sum
	if unsure {
		var err error
		sum, err = fileops.SumOf(path)
		if errors.Is(err, fs.ErrPermission) {
			unsure = false // paperflow could read the original, so this is another file
		} else if err != nil {
			return false, fmt.Errorf("comparing %s with sorted copies: %w", name, err)
		}
	}
	w.mu.Lock()
	if unsure {
		for w.copies[sum] != 0 {
			w.moved.Wait()
		}
		if placed := w.placed[name]; w.lost[sum] != 0 && (placed.left == nil || placed.left.Sum != sum) {
			if w.lost[sum]--; w.lost[sum] == 0 {
				delete(w.lost, sum)
			}
			w.placed[name] = placedFile{left: &fileops.Left{Path: path, Sum: sum}}
		}
	}
	placed, ok := w.placed[name]
	w.mu.Unlock()
	if !ok {
		return false, nil
	}
	if placed.left == nil {
		return fileops.Unchanged(info, placed.info), nil
	}
	if !unsure {
		var err error
		if sum, err = fileops.SumOf(path); err != nil {
			return false, fmt.Errorf("comparing %s with its sorted copy: %w", name, err)
		}
	}
	if sum != placed.left.Sum {
		w.forget(name)
		return false, nil
	}
	return true, nil
}

// finish ends an attempt, or the current one if that is nil, and starts the next one if that
// is due, also while the watcher stops: its file has settled. An attempt ends once the file
// is moved: ingesting it can take long, and a new file at path does not have to wait for that.
func (w *Watcher) finish(path string, ended *attempt) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if ended != nil && w.running[path] != ended {
		return // it has moved its file, and another one can be running
	}
	delete(w.running, path)
	if next := w.pending[path]; next != nil && next.due {
		w.start(path, next)
	}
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
	if hidden(path) {
		return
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

	// A path can also lead to a file that has another name, see fileops.IsListed. Everything
	// that depends on the name, from the excluded patterns to one attempt at a time, would be
	// wrong for that file. Which one it is does not matter: a rescan finds every file that has
	// changed, and leaves the others.
	listed, err := isListed(path)
	if err != nil && !fileops.IsGone(err) {
		log.Printf("looking for the name of %s: %v, trying again in %s", filename, err, w.inUseRetry)
		w.retryLater(path)
		return
	}
	if !listed {
		w.forget(filename)
		if _, err := stat(path); !fileops.IsGone(err) {
			select {
			case w.otherName <- struct{}{}:
			default: // due already
			}
		}
		return
	}

	// Skip excluded patterns.
	for _, pattern := range w.config.Exclude.Patterns {
		if matched, _ := filepath.Match(pattern, filename); matched {
			log.Printf("skipping excluded file: %s", filename)
			return
		}
	}

	info, err := fileops.Describe(path)
	if fileops.IsGone(err) {
		w.forget(filename)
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

	if placed, err := w.hasCopy(path, info); err != nil {
		log.Printf("%v, trying again in %s", err, w.inUseRetry)
		w.retryLater(path)
		return
	} else if placed {
		log.Printf("skipping %s: it has a sorted copy already", filename)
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
		if running := w.running[path]; running == nil || !running.created {
			w.placed[filename] = placedFile{info: info}
		}
		w.mu.Unlock()
		w.notifier.Send("Not ingested", fmt.Sprintf("The sorted copy of %s was changed at once, or could not be checked or written to disk. The original stays in %s.", filename, w.watchDir))
		return
	}
	if err != nil {
		log.Printf("error processing %s: %v", filename, err)
		return
	}
	w.notifier.Notify(result)
	if result.Left != nil {
		where := ""
		if result.Left.Path == "" {
			where = " It can have another name now, also a hidden one."
		} else if name := filepath.Base(result.Left.Path); name != filename {
			where = fmt.Sprintf(" It is called %s now.", name)
		}
		log.Printf("%s has a sorted copy, but could not be removed: it stays until its content changes.%s", filename, where)
		w.notifier.Send("Original kept", fmt.Sprintf("%s was sorted, but the original could not be removed from %s.%s Compare it with the sorted copy before you delete it.", filename, w.watchDir, where))
	}
}
