package app

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// beginPageBuild counts a page that Ether is building as a waiting client: the
// upgrade's copy and the other work after a start give way to it.
func (a *App) beginPageBuild() func() {
	a.pageBuilds.Add(1)
	if a.sqliteReadGate == nil {
		return func() { a.pageBuilds.Add(-1) }
	}
	done := a.sqliteReadGate.ClientRequest()
	return func() { done(); a.pageBuilds.Add(-1) }
}

// countAsking counts the requests of an app that somebody sits in front of as pages that
// are built, from their beginning to their end. On PostgreSQL nothing else sees them.
func countAsking(surface string, pages *atomic.Int64, next http.Handler) http.Handler {
	if pages == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if asksForPage(surface, r) {
			ctx, done := countWaiting(r.Context(), func() func() { pages.Add(1); return func() { pages.Add(-1) } })
			defer done()
			r = r.WithContext(ctx)
		}
		next.ServeHTTP(w, r)
	})
}

// countWaiting enters a request into a count until done, but for the times in which it only
// waits for late rows (core.DuringLateRows). A handler can go on after its request is over;
// it doesn't come back into the count then.
func countWaiting(ctx context.Context, enter func() (leave func())) (counted context.Context, done func()) {
	var mu sync.Mutex
	leave, away, over := enter(), false, false
	pause := func() (back func()) {
		mu.Lock()
		defer mu.Unlock()
		if away || over {
			return func() {}
		}
		leave()
		away = true
		return func() {
			mu.Lock()
			defer mu.Unlock()
			if away = false; !over {
				leave = enter()
			}
		}
	}
	return core.WithWaitingCount(ctx, pause), func() {
		mu.Lock()
		defer mu.Unlock()
		if !away && !over {
			leave()
		}
		over = true
	}
}

// somebodyWaits reports that a page is being built or read for somebody.
func (a *App) somebodyWaits() bool {
	return a.pageBuilds.Load() > 0 || a.sqliteReadGate.ClientBusy() || frontend.HomeBuildsUnderWay()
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
	viewers := a.homesAhead(ctx)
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

// homesAhead is whose pages are prepared after a start: the viewers seen last, and the
// owner in any case.
func (a *App) homesAhead(ctx context.Context) []int64 {
	viewers := a.users.RecentViewers(time.Now().Add(-aheadSeen), aheadViewers)
	owner, err := a.users.Owner(ctx)
	if err != nil || slices.Contains(viewers, owner.ID) {
		return viewers
	}
	return append(viewers[:min(len(viewers), aheadViewers-1)], owner.ID)
}

// prepareLiveHomes works out the live rows of the viewers seen last, for the apps
// that ask for a whole Home at once. They are kept in memory only, so the first
// Home after every start came without them.
func (a *App) prepareLiveHomes(ctx context.Context) {
	if a.livetv == nil || a.users == nil || smallCatalogueHost() || !a.listening.wait(ctx) {
		return
	}
	cfg := a.cfg.Read()
	if !cfg.LiveTV.AppsOffered() || !a.livetv.Enabled() {
		return
	}
	// It reads all channels and makes their guides. Somebody who opens Home meanwhile has
	// theirs made at once.
	if awaitQuiet(ctx, settledAfter, a.somebodyWaits) != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, aheadLimit)
	defer cancel()
	start := time.Now()
	viewers := a.homesAhead(ctx)
	for _, app := range []string{"plex", "vela", "jellyfin", "emby"} {
		if !frontendDesired(cfg, frontend.Protocol(app)) {
			continue
		}
		for _, id := range viewers {
			viewer, err := a.users.PolicyUser(ctx, id)
			if err == nil {
				err = a.livetv.PrepareHome(core.WithLiveApp(ctx, app), viewer)
			}
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				a.log.Debug("prepare live rows ahead", "app", app, "viewer", id, "err", err)
			}
		}
	}
	a.log.Debug("live rows prepared ahead", "viewers", len(viewers), "took", time.Since(start).Round(time.Millisecond))
}
