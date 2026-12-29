package catalog

import (
	"context"
	"time"
)

const (
	// clientPauseLimit is the longest one round of background work stands back for
	// people in all. A server on which somebody always waits still gets it done.
	clientPauseLimit = 5 * time.Minute
	clientPauseStep  = 250 * time.Millisecond
)

// WithClientBusy tells the catalogue whether somebody waits for a page now.
// Without it nobody ever does.
func WithClientBusy(busy func() bool) Option {
	return func(c *Catalog) { c.clientBusy = busy }
}

// clientPause makes one round of background work wait while somebody waits for a
// page. Ask it before taking a worker, a connection or a lock, never with one in
// hand.
type clientPause struct {
	busy  func() bool
	until time.Time
}

func (c *Catalog) newClientPause() *clientPause {
	return &clientPause{busy: c.clientBusy, until: time.Now().Add(clientPauseLimit)}
}

// wait reports false when ctx ended.
func (p *clientPause) wait(ctx context.Context) bool {
	for p != nil && p.busy != nil && p.busy() && time.Now().Before(p.until) {
		if !sleepCtx(ctx, clientPauseStep) {
			return false
		}
	}
	return ctx.Err() == nil
}
