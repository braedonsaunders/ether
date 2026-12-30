package transcode

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"time"
)

var (
	errDownloadStalled         = errors.New("transcode: download encoder stalled")
	errDownloadFinalizeStalled = errors.New("transcode: download finalization stalled")
	downloadFinalizeTimeout    = 2 * time.Minute
	downloadFinalizeTail       = 3 * time.Second
)

// downloadProgressWatch tracks meaningful output progress. The parser is
// driven by the runner's output goroutine; the monitor reads it concurrently.
type downloadProgressWatch struct {
	mu     sync.Mutex
	parser progressParser
	lines  lineWriter
	film   time.Duration
	frame  int64
	out    time.Duration
	ended  bool
	last   time.Time
	dst    io.Writer
}

func newDownloadProgressWatch(dst io.Writer, film time.Duration) *downloadProgressWatch {
	w := &downloadProgressWatch{last: time.Now(), film: film, dst: dst}
	w.lines.fn = func(line string) {
		p, ok := w.parser.line(line)
		if !ok {
			return
		}
		w.mu.Lock()
		if p.Frame > w.frame || p.OutTime > w.out || (p.Ended && !w.ended) {
			w.last = time.Now()
			if p.Frame > w.frame {
				w.frame = p.Frame
			}
			if p.OutTime > w.out {
				w.out = p.OutTime
			}
			if p.Ended {
				w.ended = true
			}
		}
		w.mu.Unlock()
	}
	return w
}
func (w *downloadProgressWatch) Write(p []byte) (int, error) {
	_, _ = w.lines.Write(p)
	if w.dst != nil {
		return w.dst.Write(p)
	}
	return len(p), nil
}
func (w *downloadProgressWatch) touch(now time.Time) {
	w.mu.Lock()
	if now.After(w.last) {
		w.last = now
	}
	w.mu.Unlock()
}
func (w *downloadProgressWatch) nearEnd() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ended {
		return true
	}
	if w.film <= 0 {
		return false
	}
	return w.out+min(downloadFinalizeTail, w.film/10) >= w.film
}
func (w *downloadProgressWatch) idle(now time.Time) time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	return now.Sub(w.last)
}

// runDownloadWatched cancels and reaps a conversion that stops advancing.
// Unlike progressive output, a download's unpublished partial file can be
// discarded and retried from the start. During MP4 trailer/flush finalization,
// ffmpeg emits no progress lines while finalizing the file, so file writes
// (size/mtime) and a 2-minute quiet pause prevent killing a complete run.
func (d *DownloadRemuxer) runDownloadWatched(ctx context.Context, cmd Command, part string, film time.Duration, grow func(int64) error) error {
	timeout := d.m.opts.stallTimeout
	attempt, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	watch := newDownloadProgressWatch(cmd.Stdout, film)
	cmd.Stdout = watch
	done := make(chan error, 1)
	go func() { done <- d.m.runner.Run(attempt, cmd) }()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	var lastSize int64
	var lastMod time.Time
	for {
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			cancel(ctx.Err())
			<-done
			return ctx.Err()
		case now := <-ticker.C:
			if info, err := os.Stat(part); err == nil {
				if err := grow(info.Size()); err != nil {
					cancel(err)
					<-done
					return err
				}
				if info.Size() > lastSize || (!lastMod.IsZero() && info.ModTime().After(lastMod)) {
					watch.touch(now)
				}
				if info.Size() > lastSize {
					lastSize = info.Size()
				}
				if info.ModTime().After(lastMod) {
					lastMod = info.ModTime()
				}
			}
			if timeout <= 0 {
				continue
			}
			limit := timeout
			stallErr := errDownloadStalled
			if watch.nearEnd() {
				limit = max(timeout, downloadFinalizeTimeout)
				stallErr = errDownloadFinalizeStalled
			}
			if watch.idle(now) >= limit {
				select {
				case err := <-done:
					return err
				default:
				}
				cancel(stallErr)
				if err := <-done; err == nil {
					return nil
				}
				return stallErr
			}
		}
	}
}
