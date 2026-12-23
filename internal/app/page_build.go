package app

import (
	"context"
	"time"
)

// beginPageBuild counts a page that Ether is building as a waiting client: the
// upgrade's copy and the other work after a start give way to it.
func (a *App) beginPageBuild() func() {
	if a.sqliteReadGate == nil {
		return func() {}
	}
	return a.sqliteReadGate.ClientRequest()
}

const (
	// Whose recommendations are read before they ask for a page.
	aheadViewers = 3
	aheadSeen    = 7 * 24 * time.Hour
	// aheadLimit ends the wait for a moment without clients.
	aheadLimit = 2 * time.Minute
)

// readHomeAhead begins to read the recommendations of the viewer seen last while
// the rest of the server is built: a Home that comes as soon as Ether listens
// would wait for them.
func (a *App) readHomeAhead() {
	if a.opts.front == nil || a.users == nil || smallCatalogueHost() {
		return
	}
	if viewers := a.users.RecentViewers(time.Now().Add(-aheadSeen), 1); len(viewers) == 1 {
		a.personalize.ReadAhead(viewers[0])
	}
}

// loadHomesAhead reads the stored recommendations of the viewers seen last, once
// Ether listens. They are megabytes a first Home would otherwise wait for. Clients
// go first, and the other work after a start waits as for a page.
func (a *App) loadHomesAhead(ctx context.Context) {
	if a.personalize == nil || a.users == nil || smallCatalogueHost() || !a.listening.wait(ctx) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, aheadLimit)
	defer cancel()
	viewers := a.users.RecentViewers(time.Now().Add(-aheadSeen), aheadViewers)
	start := time.Now()
	err := a.personalize.LoadModels(ctx, viewers, func(ctx context.Context) (func(), error) {
		if err := awaitIdle(ctx, a.sqliteReadGate.ClientBusy); err != nil {
			return nil, err
		}
		return a.beginPageBuild(), nil
	})
	a.log.Debug("recommendations loaded ahead", "viewers", len(viewers), "took", time.Since(start).Round(time.Millisecond), "err", err)
}

// awaitIdle returns once busy reports no client.
func awaitIdle(ctx context.Context, busy func() bool) error {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for busy() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
	return ctx.Err()
}
