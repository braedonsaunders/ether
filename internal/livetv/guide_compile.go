package livetv

import (
	"context"
	"sync"
	"time"
)

type guideCompileResult struct {
	ready    chan struct{}
	snapshot *virtualGuideSnapshot
	err      error
}

// guideCompileCache belongs to a single refresh pass, shared by all workers.
// It retains only the current pass's new/shared tables, never a second lineup.
type guideCompileCache struct {
	mu          sync.Mutex
	entries     map[string]*guideCompileResult
	programming map[programmingKey]string
}

type programmingKey struct {
	channel  string
	revision uint64
}

// programmingOf writes out a channel's programming once in a pass, which reads
// each channel once; a build asks for it three times.
func (c *guideCompileCache) programmingOf(channel Channel, revision uint64) string {
	key := programmingKey{channel.ID, revision}
	c.mu.Lock()
	known, ok := c.programming[key]
	c.mu.Unlock()
	if ok {
		return known
	}
	known = snapshotInputFingerprint(channel, revision)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.programming == nil {
		c.programming = map[programmingKey]string{}
	}
	c.programming[key] = known
	return known
}

// A channel's guide depends on its programming, graphics and reels; never on
// availability, which only changes what airs inside a slot.
func (c *guideCompileCache) fingerprint(s *Service, channel Channel, revision uint64, _ time.Time) string {
	recipe := s.snapshotFingerprintOf(channel, c.programmingOf(channel, revision))
	if channel.lengths != nil {
		recipe += ":" + channel.lengths.digest
	}
	return recipe
}
func (c *guideCompileCache) remember(key string, snapshot *virtualGuideSnapshot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]*guideCompileResult{}
	}
	if c.entries[key] != nil {
		return
	}
	ready := make(chan struct{})
	close(ready)
	c.entries[key] = &guideCompileResult{ready: ready, snapshot: snapshot}
}
func (c *guideCompileCache) build(ctx context.Context, key string, build func() (*virtualGuideSnapshot, error)) (*virtualGuideSnapshot, error) {
	c.mu.Lock()
	if c.entries == nil {
		c.entries = map[string]*guideCompileResult{}
	}
	if existing := c.entries[key]; existing != nil {
		c.mu.Unlock()
		select {
		case <-existing.ready:
			return existing.snapshot, existing.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	result := &guideCompileResult{ready: make(chan struct{})}
	c.entries[key] = result
	c.mu.Unlock()
	result.snapshot, result.err = build()
	close(result.ready)
	return result.snapshot, result.err
}
