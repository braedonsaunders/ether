package scan

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
)

// eventSource is the slice of fsnotify the watcher uses, so tests can
// drive debounce logic with a fake source under testing/synctest.
type eventSource interface {
	Events() <-chan fsnotify.Event
	Errors() <-chan error
	Add(string) error
	Close() error
}

type fsnotifySource struct{ w *fsnotify.Watcher }

func (s fsnotifySource) Events() <-chan fsnotify.Event { return s.w.Events }
func (s fsnotifySource) Errors() <-chan error          { return s.w.Errors }
func (s fsnotifySource) Add(p string) error            { return s.w.Add(p) }
func (s fsnotifySource) Close() error                  { return s.w.Close() }

// RescanFunc runs a targeted rescan of one directory of a root.
type RescanFunc func(ctx context.Context, rootID, dirRel string) error

// Watcher turns filesystem events into debounced, targeted rescans of
// only the directory that changed. On network roots it reports Polling
// and does nothing: the caller drives Scanner.PollOnce on its own
// interval, because file watching cannot see other machines' writes.
type Watcher struct {
	scanner  *Scanner
	rescan   RescanFunc
	debounce time.Duration
	// stat reports whether an event path is a new directory. Injectable
	// so debounce can be tested under testing/synctest without real I/O.
	stat func(string) (os.FileInfo, error)

	mu      sync.Mutex
	sources map[string]eventSource // rootID
	status  map[string]RootStatus
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

// WatchOptions tunes a Watcher.
type WatchOptions struct {
	// Debounce is the quiet period before a burst of events becomes one
	// rescan per directory. Defaults to 500ms.
	Debounce time.Duration
	// Rescan overrides the rescan action (tests). Defaults to
	// Scanner.Rescan.
	Rescan RescanFunc
}

// NewWatcher builds a watcher over all registered roots.
func (s *Scanner) NewWatcher(opts WatchOptions) *Watcher {
	w := &Watcher{
		scanner:  s,
		stat:     os.Stat,
		debounce: opts.Debounce,
		sources:  make(map[string]eventSource),
		status:   make(map[string]RootStatus),
		rescan:   opts.Rescan,
	}
	if w.debounce <= 0 {
		w.debounce = 500 * time.Millisecond
	}
	if w.rescan == nil {
		w.rescan = func(ctx context.Context, rootID, dirRel string) error {
			_, err := s.Rescan(ctx, rootID, dirRel)
			return err
		}
	}
	return w
}

// Status returns the last watch status for a root (Watching or Polling).
func (w *Watcher) Status(rootID string) RootStatus {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.status[rootID]
}

// Start begins watching every local root. Network roots and roots that
// hit the OS watch limit are reported as Polling through Status and the
// scanner Sink.
func (w *Watcher) Start(ctx context.Context) error {
	ctx, w.cancel = context.WithCancel(ctx)
	for _, root := range w.scanner.roots {
		var rec RootRecord
		var have bool
		if w.scanner.State != nil {
			rec, have, _ = w.scanner.State.RootRecord(root.ID)
		}
		st, online := w.scanner.rootOnline(root, rec, have)
		if !online {
			continue
		}
		if st.Network {
			st.Polling = true
			w.setStatus(st)
			continue
		}
		fw, err := fsnotify.NewWatcher()
		if err != nil {
			st.Polling = true
			st.Reason = "file watching is not available, so the folder is checked on a timer"
			w.setStatus(st)
			continue
		}
		src := fsnotifySource{fw}
		if err := w.addTree(src, root); err != nil {
			_ = src.Close()
			st.Polling = true
			if isWatchLimit(err) {
				st.Reason = "the system watch limit was reached, so the folder is checked on a timer"
			} else {
				st.Reason = "file watching could not start, so the folder is checked on a timer"
			}
			w.setStatus(st)
			continue
		}
		st.Watching = true
		w.setStatus(st)
		w.mu.Lock()
		w.sources[root.ID] = src
		w.mu.Unlock()
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			w.run(ctx, root, src)
		}()
	}
	return nil
}

func (w *Watcher) setStatus(st RootStatus) {
	w.mu.Lock()
	w.status[st.RootID] = st
	w.mu.Unlock()
	if w.scanner.Sink != nil {
		_ = w.scanner.Sink.RootStatus(st)
	}
}

// Close stops all watching and waits for goroutines to finish.
func (w *Watcher) Close() {
	if w.cancel != nil {
		w.cancel()
	}
	w.mu.Lock()
	for _, src := range w.sources {
		_ = src.Close()
	}
	w.mu.Unlock()
	w.wg.Wait()
}

// addTree registers every directory under root (names only; clutter and
// disc internals are skipped).
func (w *Watcher) addTree(src eventSource, root Root) error {
	return filepath.WalkDir(root.Path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		if p != root.Path && (isClutter(d.Name()) || isDiscDir(p)) {
			return filepath.SkipDir
		}
		return src.Add(p)
	})
}

func isWatchLimit(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || strings.Contains(err.Error(), "no space left on device") ||
		strings.Contains(err.Error(), "watch limit") || strings.Contains(err.Error(), "too many open files")
}

// run debounces events per directory. It uses only channels and a timer,
// so it can run under testing/synctest with a fake source.
func (w *Watcher) run(ctx context.Context, root Root, src eventSource) {
	pending := make(map[string]bool)
	var timer *time.Timer
	var timerC <-chan time.Time
	arm := func() {
		if timer == nil {
			timer = time.NewTimer(w.debounce)
			timerC = timer.C
			return
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(w.debounce)
	}
	for {
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return
		case ev, ok := <-src.Events():
			if !ok {
				return
			}
			dirAbs := ev.Name
			if st, err := w.stat(ev.Name); err == nil && st.IsDir() && ev.Op&fsnotify.Create != 0 {
				// New directory: watch it (and any already-present subdirs)
				// and rescan its parent so new subtrees and disc dirs are seen.
				if !isClutter(filepath.Base(ev.Name)) && !isDiscDir(ev.Name) {
					if err := w.addTree(src, Root{ID: root.ID, Path: ev.Name}); err != nil && isWatchLimit(err) {
						st := w.Status(root.ID)
						st.Watching = false
						st.Polling = true
						st.Reason = "the system watch limit was reached, so the folder is checked on a timer"
						w.setStatus(st)
					}
				}
				if filepath.Clean(ev.Name) != filepath.Clean(root.Path) {
					dirAbs = filepath.Dir(ev.Name)
				}
			} else if filepath.Clean(ev.Name) != filepath.Clean(root.Path) {
				dirAbs = filepath.Dir(ev.Name)
			}
			rel, err := filepath.Rel(root.Path, dirAbs)
			if err != nil || strings.HasPrefix(rel, "..") {
				continue
			}
			pending[normName(slashClean(filepath.ToSlash(rel)))] = true
			arm()
		case _, ok := <-src.Errors():
			if !ok {
				return
			}
			// Watch errors surface as a fallback to polling.
			st := w.Status(root.ID)
			st.Watching = false
			st.Polling = true
			st.Reason = "file watching hit a problem, so the folder is checked on a timer"
			w.setStatus(st)
		case <-timerC:
			dirs := pending
			pending = make(map[string]bool)
			for dir := range dirs {
				_ = w.rescan(ctx, root.ID, dir)
			}
		}
	}
}
