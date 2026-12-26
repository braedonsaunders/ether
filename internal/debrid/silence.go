package debrid

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// silenceClock tells how long the media requests of one file have been out without a
// byte. Every answer starts it anew, a refusal too: a server that says no isn't silent,
// and neither is the rest after it. A new request after a silent one goes on counting.
type silenceClock struct {
	mu    sync.Mutex
	since time.Time // of the first request, or the last byte; zero while nothing is awaited
	ended time.Time // when the last request gave up
	open  int

	byteAt  time.Time // the last byte of the film
	refused time.Time // the server's last error or refusal; zero once it gave again
}

// silenceRests is how long a server that went silent may be left alone, for a new link or
// a rest, and still counts as silent.
const silenceRests = 30 * time.Second

type silenceKey struct{}

func silenceFrom(ctx context.Context) *silenceClock {
	c, _ := ctx.Value(silenceKey{}).(*silenceClock)
	return c
}

// asked notes a request that goes out now. wakes is a server that may need long for its
// first byte, such as a cloud drive: it is silent only once it has begun.
func (c *silenceClock) asked(now time.Time, wakes bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.open == 0 && now.Sub(c.ended) > silenceRests {
		c.since = time.Time{}
	}
	c.open++
	if c.since.IsZero() && !wakes {
		c.since = now
	}
}

// heard notes an answer.
func (c *silenceClock) heard(now time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.since = now
}

// done notes the end of a request. gaveUp is one that ended because nothing came.
func (c *silenceClock) done(now time.Time, gaveUp bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.open--
	c.ended = now
	if c.open == 0 && !gaveUp {
		c.since = time.Time{}
	}
}

func (c *silenceClock) silent(now time.Time) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.since.IsZero() || c.open == 0 && now.Sub(c.ended) > silenceRests {
		return 0
	}
	return max(0, now.Sub(c.since))
}

// timedOut reports a request that ended because its server didn't answer in time.
func timedOut(err error) bool {
	var ne net.Error
	return errors.Is(err, errBodyStalled) || errors.As(err, &ne) && ne.Timeout()
}

// SilentFor implements core.SilentSource.
func (s *httpSource) SilentFor() time.Duration { return s.f.silence.silent(time.Now()) }

var _ core.SilentSource = (*httpSource)(nil)

// givesFor is how long after its last byte a server still counts as giving. One that
// sends the film and turns down one more connection beside it isn't refusing.
const givesFor = 3 * time.Second

// gave notes a byte, of the film or of a page that explains an error.
func (c *silenceClock) gave(now time.Time, media bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.since = now
	if media {
		c.byteAt, c.refused = now, time.Time{}
	}
}

// answered keeps whether the server's last answer was an error of its own or a refusal.
func (c *silenceClock) answered(now time.Time, status int) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case status == http.StatusOK || status == http.StatusPartialContent:
		c.refused = time.Time{}
	case status >= 500 || status == http.StatusTooManyRequests:
		c.refused = now
	}
}

func (c *silenceClock) refuses(now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.refused.IsZero() && now.Sub(c.refused) <= silenceRests && now.Sub(c.byteAt) > givesFor
}

// Refuses implements core.RefusingSource.
func (s *httpSource) Refuses() bool { return s.f.silence.refuses(time.Now()) }

var _ core.RefusingSource = (*httpSource)(nil)
