package debrid

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/webfolder"
)

const (
	// folderWait is how long a read may wait for the next byte from the address
	// while the film is starting. A service that is only slow is just as slow
	// behind its mount.
	folderWait = 2500 * time.Millisecond
	// folderWaitLater is the same for a film that has shown a picture, if the
	// player doesn't tell how long it can wait.
	folderWaitLater = 3 * time.Second
	// folderCancelled is before a read asks again whose request was ended.
	folderCancelled = 10 * time.Millisecond
)

// folderWay is where a play of a folder's film is read from: the folder's web
// address, until a read that the player waits for gets nothing from it for too long
// or the address fails. The play then leaves it for good. From the first byte that
// is missing on, everything comes from the folder's file, as in a play without an
// address.
type folderWay struct {
	play   webfolder.File
	base   context.Context // the values of the play's request, until the source closes
	cancel context.CancelFunc
	unbind func() bool
	stop   func()       // ends the requests to the address
	finish func() error // and waits for them; may be called more than once

	started  atomic.Bool // a picture was shown
	delivers atomic.Bool // the address gave the player more than the start
	left     atomic.Bool
	file     atomic.Pointer[folderFile]

	mu     sync.Mutex
	ended  bool
	opened chan struct{} // closes when the folder's file is open, or can't be
	err    error         // why it can't; set before opened closes
}

type folderFile struct{ core.MediaSource }

type folderRead func(ctx context.Context, p []byte, off int64) (int, error)

func (w *folderWay) begin(ctx context.Context, play webfolder.File) {
	w.play, w.opened = play, make(chan struct{})
	w.base, w.cancel = context.WithCancel(context.WithoutCancel(ctx))
	if until := play.Grant.Until; until != nil {
		w.unbind = context.AfterFunc(until, func() { w.leave(webfolder.Changed) })
	}
}

func (w *folderWay) folder() core.MediaSource {
	if f := w.file.Load(); f != nil {
		return f.MediaSource
	}
	return nil
}

// leave sends the play to the folder's file. It doesn't wait for anything.
func (w *folderWay) leave(why error) {
	w.mu.Lock()
	first := !w.ended && !w.left.Swap(true)
	w.mu.Unlock()
	if !first {
		return
	}
	w.stop()
	go func() { _ = w.finish() }()
	go w.open()
	if w.play.Left != nil && !errors.Is(why, webfolder.Changed) {
		w.play.Left(why)
	}
}

func (w *folderWay) open() {
	defer close(w.opened)
	src, err := w.play.Open(w.base)
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case err != nil:
		w.err = err
	case w.ended:
		_ = src.Close()
	default:
		w.file.Store(&folderFile{src})
	}
}

func (w *folderWay) end() {
	w.mu.Lock()
	w.ended = true
	w.mu.Unlock()
	w.cancel()
	if w.unbind != nil {
		w.unbind()
	}
}

func (w *folderWay) close() error {
	w.end()
	err := w.finish()
	if f := w.file.Load(); f != nil {
		err = errors.Join(err, f.Close())
	}
	if w.delivers.Swap(false) && !w.left.Load() && w.play.Stayed != nil {
		w.play.Stayed()
	}
	return err
}

// complete is nil if all of the n bytes at off were read. The end of the film is
// only where it ends in the library.
func (w *folderWay) complete(off int64, got, n int, err error) error {
	switch {
	case got == n, errors.Is(err, io.EOF) && off+int64(got) >= w.play.Size:
		return nil
	case err == nil || errors.Is(err, io.EOF):
		return io.ErrUnexpectedEOF
	}
	return err
}

func (w *folderWay) patience(ctx context.Context) time.Duration {
	d, told := core.AddressPatience(ctx)
	if d > 0 {
		w.started.Store(true)
		return d
	}
	if !told && w.started.Load() {
		return folderWaitLater
	}
	return folderWait
}

// watch leaves the address when a read has waited too long for its next byte. All
// bytes of the request that the read waits for count, so a service that is slow but
// steady keeps the play.
func (w *folderWay) watch(ctx context.Context) (_ context.Context, stop func()) {
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	ctx = core.WithReceived(ctx, func(int) { last.Store(time.Now().UnixNano()) })
	var mu sync.Mutex
	over := false
	var timer *time.Timer
	mu.Lock()
	defer mu.Unlock()
	timer = time.AfterFunc(w.patience(ctx), func() {
		mu.Lock()
		defer mu.Unlock()
		if over {
			return
		}
		if rest := time.Until(time.Unix(0, last.Load()).Add(w.patience(ctx))); rest > 0 {
			timer.Reset(rest)
			return
		}
		w.leave(webfolder.NoAnswer)
	})
	return ctx, func() {
		mu.Lock()
		defer mu.Unlock()
		over = true
		timer.Stop()
	}
}

func readFile(ctx context.Context, src core.MediaSource, p []byte, off int64) (int, error) {
	if r, ok := src.(core.ContextReaderAt); ok {
		return r.ReadAtContext(ctx, p, off)
	}
	return src.ReadAt(p, off)
}

// waited reports a read that the player waits for. Only such a read may lead away
// from the address.
func waited(ctx context.Context) bool {
	return !core.IsSubtitleRead(ctx) && !core.IsWarmExtras(ctx) && !core.IsBackgroundAnalysis(ctx) && !isAnalysisRead(ctx)
}

// read reads from the address, and what is missing after that from the folder if the
// play has left the address.
func (w *folderWay) read(ctx context.Context, p []byte, off int64, waited bool, web folderRead) (n int, err error) {
	if w.play.Grant.Ended() {
		w.leave(webfolder.Changed)
	}
	if !w.left.Load() {
		webCtx, stop := ctx, func() {}
		if waited {
			webCtx, stop = w.watch(ctx)
		}
		for {
			var more int
			more, err = web(webCtx, p[n:], off+int64(n))
			n += more
			// A request that Ether itself ended says nothing about the address.
			if !waited || ctx.Err() != nil || w.left.Load() || w.base.Err() != nil ||
				!errors.Is(err, context.Canceled) && !errors.Is(err, errRunCancelled) || sleep(ctx, folderCancelled) != nil {
				break
			}
		}
		stop()
		short := w.complete(off, n, len(p), err)
		if short == nil || ctx.Err() != nil {
			return n, err
		}
		if waited {
			w.leave(short)
		}
		if !w.left.Load() {
			return n, err
		}
	}
	select {
	case <-w.opened:
	case <-w.base.Done():
		return n, core.ErrSourceUnavailable
	case <-ctx.Done():
		return n, ctx.Err()
	}
	f := w.folder()
	if f == nil {
		return n, errors.Join(core.ErrSourceUnavailable, w.err)
	}
	more, err := readFile(ctx, f, p[n:], off+int64(n))
	return n + more, err
}
