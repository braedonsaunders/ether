// Package keypause remembers metadata service refusals between titles.
package keypause

import (
	"context"
	"crypto/sha256"
	"sync"
	"time"
)

type testKey struct{}

// Testing lets an explicit credential test retry authentication early.
// It still respects a server's Retry-After.
func Testing(ctx context.Context) context.Context { return context.WithValue(ctx, testKey{}, true) }

type Key [sha256.Size]byte

func For(key string) Key { return sha256.Sum256([]byte(key)) }

type state struct {
	refused, retry, wait time.Time
	pauses               int
	authErr, waitErr     error
}

type Pauses struct {
	mu      sync.Mutex
	entries map[Key]state
}

func (p *Pauses) Check(ctx context.Context, k Key) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.entries[k]
	now := time.Now()
	if now.Before(s.wait) {
		return s.waitErr
	}
	if now.Before(s.retry) && ctx.Value(testKey{}) != true {
		return s.authErr
	}
	return nil
}

// Refused counts overlapping requests as one refusal. Only a request
// sent after the first refusal can confirm it and start the backoff.
func (p *Pauses) Refused(k Key, sent time.Time, err error) {
	p.refused(k, sent, err, false)
}

// RefusedAfterRefresh records a second rejection after a bearer refresh.
func (p *Pauses) RefusedAfterRefresh(k Key, sent time.Time, err error) {
	p.refused(k, sent, err, true)
}

func (p *Pauses) refused(k Key, sent time.Time, err error, confirmed bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	s := p.entries[k]
	if now.Before(s.retry) || sent.Before(s.refused) {
		return
	}
	if confirmed || !s.refused.IsZero() {
		s.authErr = err
		s.retry = now.Add(min(30*time.Minute, 5*time.Minute<<min(s.pauses, 3)))
		s.pauses++
	}
	s.refused = now
	if p.entries == nil {
		p.entries = make(map[Key]state)
	}
	p.entries[k] = s
}

func (p *Pauses) Wait(k Key, delay time.Duration, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.entries[k]
	until := time.Now().Add(min(24*time.Hour, max(time.Second, delay)))
	if !until.After(s.wait) {
		return
	}
	s.wait, s.waitErr = until, err
	if p.entries == nil {
		p.entries = make(map[Key]state)
	}
	p.entries[k] = s
}

func (p *Pauses) Accepted(k Key, sent time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s, ok := p.entries[k]
	if !ok || sent.Before(s.refused) {
		return
	}
	if time.Now().Before(s.wait) {
		// A passed test can clear the refusal, never the server's wait.
		p.entries[k] = state{wait: s.wait, waitErr: s.waitErr}
		return
	}
	delete(p.entries, k)
}
