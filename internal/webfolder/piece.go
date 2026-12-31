package webfolder

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	// pieceLimit is for a piece that nobody may wait for any more, from the
	// service's answer on.
	pieceLimit = 15 * time.Second
	pieceRead  = 32 << 10
)

// Range is a part of a film on its way from a service.
type Range struct {
	Body   io.ReadCloser
	Length int64 // of this part, which may be less than was asked for
	Size   int64 // of the whole film
}

// Piece is a part of a film that loads while its start is still being compared.
// What has come can be read at once. It stays in memory, so nothing is left of it
// if that isn't the right film. A piece that doesn't come to its end is thrown away,
// and its place in the film is read like any other.
type Piece struct {
	off      int64
	stop     context.CancelFunc
	done     chan struct{}
	transfer core.SourceTransfer // tells the reads that wait of each byte

	mu      sync.Mutex
	data    []byte // what has come, in one array for the whole piece
	err     error
	more    chan struct{} // closes when something has come
	waiting int
}

// LoadPiece loads n bytes at off of a film that has size bytes. Stop ends it.
func LoadPiece(ctx context.Context, off, n, size int64, open func(context.Context) (Range, error)) *Piece {
	ctx, stop := context.WithCancel(context.WithoutCancel(ctx))
	p := &Piece{off: off, stop: stop, done: make(chan struct{}), more: make(chan struct{}), data: make([]byte, 0, n)}
	go func() {
		defer close(p.done)
		defer stop()
		from, err := open(ctx)
		if err == nil {
			err = p.load(from, size, stop)
		}
		p.come(func() {
			if p.err = err; err != nil {
				p.data = nil
			}
		})
	}()
	return p
}

func (p *Piece) load(from Range, size int64, stop func()) error {
	defer from.Body.Close()
	if from.Size != size {
		return Different
	}
	defer time.AfterFunc(pieceLimit, stop).Stop()
	p.come(func() { p.data = p.data[:0:min(int64(cap(p.data)), max(0, from.Length))] })
	for at := 0; at < cap(p.data); {
		n, err := from.Body.Read(p.data[at:min(at+pieceRead, cap(p.data))])
		if n > 0 {
			at += n
			p.come(func() { p.data = p.data[:at] })
			p.transfer.Receive(n)
		}
		if err != nil && at < cap(p.data) {
			return err
		}
	}
	return nil
}

func (p *Piece) come(change func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change()
	close(p.more)
	p.more = make(chan struct{})
}

// Stop ends the loading.
func (p *Piece) Stop() {
	if p != nil {
		p.stop()
	}
}

// StopUnread ends the loading unless a read waits for it, and returns when the
// connection is free.
func (p *Piece) StopUnread() {
	if p == nil {
		return
	}
	p.mu.Lock()
	unread := p.waiting == 0
	p.mu.Unlock()
	if unread {
		p.stop()
		<-p.done
	}
}

// Wait returns when the loading has ended.
func (p *Piece) Wait() {
	if p != nil {
		<-p.done
	}
}

// Loading reports that the piece is still on its way.
func (p *Piece) Loading() bool {
	if p == nil {
		return false
	}
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

// Span is the part of the film that comes from the piece, or that is still
// expected of it.
func (p *Piece) Span() (from, to int64) {
	if p == nil {
		return 0, 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.off, p.off + int64(cap(p.data))
}

// Here is how many bytes from off on have come.
func (p *Piece) Here(off int64) int64 {
	if p == nil || off < p.off {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return max(0, p.off+int64(len(p.data))-off)
}

// Read copies what the piece has at off, and waits for the first byte of it, at
// most until ctx ends. Nothing is copied if off is somewhere else or the byte
// doesn't come.
func (p *Piece) Read(ctx context.Context, dst []byte, off int64) int {
	if p == nil || off < p.off {
		return 0
	}
	defer p.transfer.Watch(ctx)()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.waiting++
	defer func() { p.waiting-- }()
	for {
		at := off - p.off
		if at < int64(len(p.data)) {
			return copy(dst, p.data[at:])
		}
		if at >= int64(cap(p.data)) || p.err != nil {
			return 0
		}
		more := p.more
		p.mu.Unlock()
		select {
		case <-more:
		case <-ctx.Done():
		}
		p.mu.Lock()
		if ctx.Err() != nil {
			return 0
		}
	}
}

// Start returns the first n bytes of a piece. It waits for them, but not for the rest.
func (p *Piece) Start(ctx context.Context, n int64) ([]byte, error) {
	start := make([]byte, n)
	for at := int64(0); at < n; {
		got := p.Read(ctx, start[at:], p.off+at)
		if got == 0 {
			p.mu.Lock()
			defer p.mu.Unlock()
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if failure, ok := errors.AsType[Failure](p.err); ok {
				return nil, failure
			}
			return nil, NoAnswer
		}
		at += int64(got)
	}
	return start, nil
}
