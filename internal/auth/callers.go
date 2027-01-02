package auth

import (
	"context"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/flight"
	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
)

// A token Ether never accepted costs a request to plex.tv, and only so many of
// those run at once for the whole server. One address on the internet gets a
// share of them, and its other checks wait their turn. Tokens accepted before,
// devices on the home network and requests whose address isn't known are not
// held back.
const (
	callerChecks  = 8   // at once, of MaxConcurrentValidations
	callerWaiting = 256 // more that may wait behind them
	// Running or waiting, for all addresses: what is detached from a request
	// ends here, also when the database or plex.tv stand still.
	maxTokenChecks = 2048
	checkTimeout   = 20 * time.Second
)

type caller struct {
	turns  chan struct{}
	checks int // running or waiting
}

type callers struct {
	mu     sync.Mutex
	byAddr map[string]*caller
}

// join counts a check of this address, or says that too many wait already.
func (c *callers) join(key string) *caller {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := c.byAddr[key]
	if a == nil {
		if c.byAddr == nil {
			c.byAddr = map[string]*caller{}
		}
		a = &caller{turns: make(chan struct{}, callerChecks)}
		c.byAddr[key] = a
	}
	if a.checks >= callerChecks+callerWaiting {
		return nil
	}
	a.checks++
	return a
}

func (c *callers) leave(key string, a *caller) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if a.checks--; a.checks == 0 {
		delete(c.byAddr, key)
	}
}

// turn waits until this address may have a token checked; done gives it back.
func (s *Service) turn(ctx context.Context, h string) (done func(), err error) {
	ip := clientnet.Caller(ctx)
	if !ip.IsValid() || clientnet.LAN(ip) || s.acceptedBefore(ctx, h) {
		return func() {}, nil
	}
	key := clientnet.LimitKey(ip)
	a := s.callers.join(key)
	if a == nil {
		return nil, flight.ErrCapacity
	}
	select {
	case a.turns <- struct{}{}:
	case <-ctx.Done():
		s.callers.leave(key, a)
		return nil, flight.ErrCapacity
	}
	return func() {
		<-a.turns
		s.callers.leave(key, a)
	}, nil
}

// acceptedBefore covers a token whose cached answer ran out and, across a
// restart, every token Ether once let in.
func (s *Service) acceptedBefore(ctx context.Context, h string) bool {
	s.mu.RLock()
	_, cached := s.pos[h]
	s.mu.RUnlock()
	return cached || s.plexChecked(ctx, h)
}

// checkToken is one check of an unknown token, within the address's share and
// the server's.
func (s *Service) checkToken(ctx context.Context, token, h string, ownerRead bool) (validation, error) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	done, err := s.turn(ctx, h)
	if err != nil {
		return validation{}, err
	}
	defer done()
	if s.checking.Add(1) > int32(s.o.MaxConcurrentValidations) {
		s.checking.Add(-1)
		return validation{}, flight.ErrCapacity
	}
	defer s.checking.Add(-1)
	return s.validateOnce(ctx, token, h, ownerRead)
}
