package core

import (
	"context"
	"slices"
	"strings"
	"sync"
)

// PrivateHashes is the set of lower-cased info hashes of the private
// torrent copies a search saw, kept beside its results: a later
// de-duplication or filter may drop a private copy while a public copy of
// the same torrent stays, and the search-time cache-hint ask must still
// leave that hash out. A record noted to also notes to its parent, so a
// query's own record (stored with its cached results) adds to its
// search's.
type PrivateHashes struct {
	parent *PrivateHashes
	mu     sync.Mutex
	set    map[string]bool
}

type privateHashesKey struct{}

// WithPrivateHashes returns ctx carrying a new record, a child of ctx's.
func WithPrivateHashes(ctx context.Context) (context.Context, *PrivateHashes) {
	p := &PrivateHashes{parent: PrivateHashesFrom(ctx)}
	return context.WithValue(ctx, privateHashesKey{}, p), p
}

// PrivateHashesFrom returns ctx's record, or nil.
func PrivateHashesFrom(ctx context.Context) *PrivateHashes {
	p, _ := ctx.Value(privateHashesKey{}).(*PrivateHashes)
	return p
}

// NotePrivate records in ctx's record the hash of every private torrent in
// rels, fallbacks included.
func NotePrivate(ctx context.Context, rels []Release) {
	p := PrivateHashesFrom(ctx)
	if p == nil {
		return
	}
	var hashes []string
	var walk func([]Release)
	walk = func(rels []Release) {
		for _, r := range rels {
			if r.Private && r.InfoHash != "" {
				hashes = append(hashes, r.InfoHash)
			}
			walk(r.Fallbacks)
		}
	}
	walk(rels)
	p.add(hashes)
}

// NotePrivateHashes records hashes in ctx's record.
func NotePrivateHashes(ctx context.Context, hashes []string) {
	PrivateHashesFrom(ctx).add(hashes)
}

func (p *PrivateHashes) add(hashes []string) {
	if len(hashes) == 0 {
		return
	}
	for ; p != nil; p = p.parent {
		p.mu.Lock()
		if p.set == nil {
			p.set = map[string]bool{}
		}
		for _, h := range hashes {
			p.set[strings.ToLower(h)] = true
		}
		p.mu.Unlock()
	}
}

// Hashes returns the record's hashes, sorted; nil for a nil record.
func (p *PrivateHashes) Hashes() []string {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.set) == 0 {
		return nil
	}
	out := make([]string, 0, len(p.set))
	for h := range p.set {
		out = append(out, h)
	}
	slices.Sort(out)
	return out
}
