package clusterbus

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// Snapshot caches one immutable read result. The generation prevents an
// in-flight read from installing a value after a committed write.
type Snapshot[T any] struct {
	mu           sync.Mutex
	generation   atomic.Uint64
	value        T
	loaded       uint64
	expires      time.Time
	ready        bool
	invalidation *Invalidator
	ttl          time.Duration
}

// NewSnapshot follows committed writes on the cluster bus. A positive ttl
// bounds the impact of missed notifications during a rolling upgrade.
func NewSnapshot[T any](bus Bus, topic string, ttl time.Duration) *Snapshot[T] {
	s := &Snapshot[T]{ttl: ttl}
	s.invalidation = NewInvalidator(bus, topic, nil, func(context.Context, []string, bool) {
		s.Invalidate()
	})
	return s
}

func (s *Snapshot[T]) Close()      { s.invalidation.Close() }
func (s *Snapshot[T]) Invalidate() { s.generation.Add(1) }

func (s *Snapshot[T]) Changed() {
	s.Invalidate()
	s.invalidation.Notify("")
}

// Current reads an already loaded snapshot without starting a full read.
func (s *Snapshot[T]) Current() (T, bool) {
	if s == nil {
		var zero T
		return zero, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.value, s.ready && s.loaded == s.generation.Load() && (s.ttl == 0 || time.Now().Before(s.expires))
}

func (s *Snapshot[T]) Read(ctx context.Context, load func() (T, error)) (T, error) {
	if s == nil {
		return load()
	}
	if err := ctx.Err(); err != nil {
		var zero T
		return zero, err
	}
	generation := s.generation.Load()
	if value, ok := s.Current(); ok {
		return value, nil
	}
	now := time.Now()
	value, err := load()
	if err == nil {
		s.mu.Lock()
		if generation == s.generation.Load() {
			s.value, s.loaded, s.ready = value, generation, true
			s.expires = now.Add(s.ttl)
		}
		s.mu.Unlock()
	}
	return value, err
}
