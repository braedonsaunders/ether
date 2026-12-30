package core

import (
	"context"
	"sync"
)

type pressKey struct{}

// press is what one press of Play has learned about the copies of its title.
type press struct {
	mu     sync.Mutex
	order  []string
	broken map[string]bool // every copy that did not open: true when it is broken, false when it only sent nothing or failed for a moment
	silent bool            // one of them sent nothing
}

func pressFrom(ctx context.Context) *press {
	p, _ := ctx.Value(pressKey{}).(*press)
	return p
}

// WithPress lets every choice made for one press of Play know which copies the
// ones before it could not open. An outer press stays the one that counts. What
// is noted ends with the press: the next one asks every copy again.
func WithPress(ctx context.Context) context.Context {
	if pressFrom(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, pressKey{}, &press{broken: make(map[string]bool)})
}

// NoteTriedVersion notes a copy that did not open in this press.
func NoteTriedVersion(ctx context.Context, id string, broken bool) {
	p := pressFrom(ctx)
	if p == nil || id == "" || IsExplicitVersionSlotSelector(id) || IsAutoVersionSelector(id) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	before, known := p.broken[id]
	if !known {
		p.order = append(p.order, id)
	}
	p.broken[id] = before || broken
}

// WithTriedVersion is NoteTriedVersion for a caller that may have no press yet.
func WithTriedVersion(ctx context.Context, id string) context.Context {
	ctx = WithPress(ctx)
	NoteTriedVersion(ctx, id, false)
	return ctx
}

// TriedVersions lists the copies that did not open in this press.
func TriedVersions(ctx context.Context) []string {
	p := pressFrom(ctx)
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	ids := make([]string, 0, len(p.order))
	for _, id := range p.order {
		if _, tried := p.broken[id]; tried {
			ids = append(ids, id)
		}
	}
	return ids
}

// RetryUnbrokenVersions lets this press ask the copies again that only sent
// nothing or failed for a moment, for when there is no other. It reports whether
// there are any.
func RetryUnbrokenVersions(ctx context.Context) bool {
	p := pressFrom(ctx)
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	kept := p.order[:0]
	for _, id := range p.order {
		if p.broken[id] {
			kept = append(kept, id)
		} else {
			delete(p.broken, id)
		}
	}
	any := len(kept) < len(p.order)
	p.order = kept
	return any
}

type silentCopyKey struct{}

// WithSilentCopy marks a Play in which a copy sent nothing. A copy
// that is known to play then comes before better ones nobody has tried: each of those
// may cost the full wait. What is not known to play is opened before its full check.
func WithSilentCopy(ctx context.Context) context.Context {
	return context.WithValue(ctx, silentCopyKey{}, true)
}

// NoteSilentCopy is WithSilentCopy for what this press chooses from now on.
func NoteSilentCopy(ctx context.Context) {
	if p := pressFrom(ctx); p != nil {
		p.mu.Lock()
		p.silent = true
		p.mu.Unlock()
	}
}

// HasSilentCopy reports WithSilentCopy or NoteSilentCopy.
func HasSilentCopy(ctx context.Context) bool {
	if silent, _ := ctx.Value(silentCopyKey{}).(bool); silent {
		return true
	}
	p := pressFrom(ctx)
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.silent
}
