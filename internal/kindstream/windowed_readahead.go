package kindstream

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/braedonsaunders/ether/internal/core"
)

// Windowed read-ahead for plugin direct streams that cost one full round trip
// per request (Easynews: about 1.4 s to the first byte of every Range, then
// 5 to 7 MB/s once bytes flow). Playback and the loopback readers ask for
// 64 KiB to 1 MiB at a time, so without a window the delivered rate is
// request size / round trip (64 KiB / 1.4 s = 43 KB/s, below a FLAC's rate).
const (
	// WindowedReadAheadMin is the first window of a sequential run and the
	// window after a seek.
	WindowedReadAheadMin = 1 << 20
	// WindowedReadAheadMax caps window growth: one 4 MiB Range measured
	// 1.8 MB/s against a 1.4 s round trip, an order above audio bitrates.
	WindowedReadAheadMax = 4 << 20
	windowedSlots        = 2
)

type windowedSlot struct {
	buf    []byte // valid bytes are buf[:len(buf)] starting at off
	off    int64
	window int
	used   uint64
}

func (s *windowedSlot) end() int64 { return s.off + int64(len(s.buf)) }

type windowedReadAhead struct {
	ByteSource
	size           int64
	minWin, maxWin int
	sem            chan struct{} // one fetch or copy at a time, cancellable
	slots          [windowedSlots]windowedSlot
	tick           uint64
}

// NewWindowedReadAhead wraps src so sequential reads of any size are served
// from large ranged reads of src. It keeps two independent windows (the
// playhead and, say, a container-index read at the tail), grows a window
// 4x per sequential refill up to maxWin, and restarts at minWin after a
// seek. At most windowedSlots*maxWin bytes are held. It is safe for
// concurrent use; reads are serialized, which matches a source that serves
// one request at a time.
func NewWindowedReadAhead(src ByteSource, minWin, maxWin int) ByteSource {
	if src == nil || src.Size() <= 0 {
		return src
	}
	if _, ok := src.(*windowedReadAhead); ok {
		return src
	}
	maxWin = max(maxWin, 1)
	minWin = min(max(minWin, 1), maxWin)
	w := &windowedReadAhead{ByteSource: src, size: src.Size(), minWin: minWin, maxWin: maxWin, sem: make(chan struct{}, 1)}
	for i := range w.slots {
		w.slots[i].off = -1
	}
	return w
}

func (w *windowedReadAhead) ReadAt(p []byte, off int64) (int, error) {
	return w.ReadAtContext(context.Background(), p, off)
}

func (w *windowedReadAhead) inner(ctx context.Context, p []byte, off int64) (int, error) {
	if cr, ok := w.ByteSource.(core.ContextReaderAt); ok {
		return cr.ReadAtContext(ctx, p, off)
	}
	return w.ByteSource.ReadAt(p, off)
}

func (w *windowedReadAhead) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("kindstream: negative read offset %d", off)
	}
	if len(p) == 0 {
		return 0, nil
	}
	if off >= w.size {
		return 0, io.EOF
	}
	select {
	case w.sem <- struct{}{}:
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	defer func() { <-w.sem }()

	total := 0
	for total < len(p) && off < w.size {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		w.tick++
		if s := w.covering(off); s != nil {
			n := copy(p[total:], s.buf[off-s.off:])
			s.used = w.tick
			total += n
			off += int64(n)
			continue
		}
		want := len(p) - total
		if rem := w.size - off; int64(want) > rem {
			want = int(rem)
		}
		if want >= w.maxWin {
			// A request at least a full window long is already one
			// round trip; read it straight into the caller's buffer.
			n, err := w.inner(ctx, p[total:total+want], off)
			total += n
			off += int64(n)
			if err != nil && !(errors.Is(err, io.EOF) && n == want) {
				return total, w.fail(err, off)
			}
			continue
		}
		s, sequential := w.slotFor(off)
		window := w.minWin
		if sequential {
			window = min(max(s.window, w.minWin/4)*4, w.maxWin)
		}
		fetch := max(window, want)
		if rem := w.size - off; int64(fetch) > rem {
			fetch = int(rem)
		}
		if cap(s.buf) < fetch {
			s.buf = make([]byte, fetch)
		}
		s.buf = s.buf[:fetch]
		s.off, s.window, s.used = off, window, w.tick
		n, err := w.inner(ctx, s.buf, off)
		s.buf = s.buf[:n]
		if n == 0 {
			s.off = -1
		}
		if n > 0 {
			c := copy(p[total:], s.buf)
			total += c
			off += int64(c)
		}
		if err != nil && !(errors.Is(err, io.EOF) && n == fetch) {
			return total, w.fail(err, off)
		}
	}
	if off >= w.size && total < len(p) {
		return total, io.EOF
	}
	return total, nil
}

func (w *windowedReadAhead) fail(err error, off int64) error {
	if errors.Is(err, io.EOF) && off < w.size {
		return io.ErrUnexpectedEOF
	}
	return err
}

func (w *windowedReadAhead) covering(off int64) *windowedSlot {
	for i := range w.slots {
		s := &w.slots[i]
		if s.off >= 0 && off >= s.off && off < s.end() {
			return s
		}
	}
	return nil
}

// slotFor picks the window to refill at off: the one that ends exactly there
// (a sequential run continues), else the least recently used one.
func (w *windowedReadAhead) slotFor(off int64) (*windowedSlot, bool) {
	var lru *windowedSlot
	for i := range w.slots {
		s := &w.slots[i]
		if s.off >= 0 && s.end() == off {
			return s, true
		}
		if lru == nil || s.used < lru.used {
			lru = s
		}
	}
	return lru, false
}
