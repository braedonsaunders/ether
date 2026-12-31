package core

import (
	"context"
	"sync"
	"sync/atomic"
)

// SourceProgress observes bytes received by a source and bytes delivered to
// its probe. The two counts can describe the same bytes at different layers.
type SourceProgress struct {
	Received func(int)
	Read     func(int)
	Answered func() // a provider answered without sending a part of the file; may be nil
	Asked    func() // a provider was asked
	outer    *SourceProgress
}

type sourceProgressKey struct{}

func WithSourceProgress(ctx context.Context, progress *SourceProgress) context.Context {
	return context.WithValue(ctx, sourceProgressKey{}, progress)
}

// WithReceived also tells received of the bytes that a read with this context waits
// for. Whoever was told before still is.
func WithReceived(ctx context.Context, received func(int)) context.Context {
	p := SourceProgress{}
	if outer := SourceProgressFrom(ctx); outer != nil {
		p = *outer
		p.outer = outer
	}
	p.Received = received
	return WithSourceProgress(ctx, &p)
}

func SourceProgressFrom(ctx context.Context) *SourceProgress {
	p, _ := ctx.Value(sourceProgressKey{}).(*SourceProgress)
	return p
}

func NoteSourceBytesRead(ctx context.Context, n int) {
	if p := SourceProgressFrom(ctx); n > 0 && p != nil && p.Read != nil {
		p.Read(n)
	}
}

// NoteProviderAnswer tells who waits for a check that the provider still answers.
func NoteProviderAnswer(ctx context.Context) {
	if p := SourceProgressFrom(ctx); p != nil && p.Answered != nil {
		p.Answered()
	}
}

// NoteProviderAsked reports that a question got its connection. Until then it waited for
// other work or for the login, and nobody could answer it.
func NoteProviderAsked(ctx context.Context) {
	if p := SourceProgressFrom(ctx); p != nil && p.Asked != nil {
		p.Asked()
	}
}

// SourceTransfer forwards incoming bytes to the callers currently waiting
// for a shared transfer. A caller with several waiters counts each byte once.
type SourceTransfer struct {
	active    atomic.Bool
	mu        sync.Mutex
	observers map[*SourceProgress]int
}

func (t *SourceTransfer) Watch(ctx context.Context) func() {
	first := SourceProgressFrom(ctx)
	for first != nil && first.Received == nil {
		first = first.outer
	}
	if t == nil || first == nil {
		return func() {}
	}
	t.mu.Lock()
	if t.observers == nil {
		t.observers = make(map[*SourceProgress]int)
	}
	for p := first; p != nil; p = p.outer {
		if p.Received != nil {
			t.observers[p]++
		}
	}
	t.active.Store(true)
	t.mu.Unlock()
	return func() {
		t.mu.Lock()
		for p := first; p != nil; p = p.outer {
			if p.Received == nil {
				continue
			}
			if t.observers[p]--; t.observers[p] == 0 {
				delete(t.observers, p)
			}
		}
		t.active.Store(len(t.observers) > 0)
		t.mu.Unlock()
	}
}

// Watched reports that a caller waits for the transfer.
func (t *SourceTransfer) Watched() bool { return t.active.Load() }

func (t *SourceTransfer) Receive(n int) {
	if n <= 0 || !t.active.Load() {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for p := range t.observers {
		p.Received(n)
	}
}
