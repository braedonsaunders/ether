package plex

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

const (
	// homeBuildSlots is how many Home screens are built for clients at once, as
	// for the other protocols. It is less than PostgreSQL's catalogue pool, so
	// lists always find a place beside a slow build.
	homeBuildSlots = 3
	// homeViewerBuilds is how many of them one viewer's apps may take.
	homeViewerBuilds = 2
	// homeBuildCeiling ends a build that can no longer be of use.
	homeBuildCeiling = 5 * time.Minute
	// homePatience is how long a request waits for a new screen while there is
	// a finished one to show. A normal server is done long before, and an app
	// that waits longer looks broken.
	homePatience = 2500 * time.Millisecond
	// homeOwnPatience is the same after a change the viewer or the owner made,
	// such as an episode watched: the old screen is only better than an error.
	homeOwnPatience = 10 * time.Second
	// homeUnfinishedPatience is the same when nothing changed, and only more of
	// what the finished screen lacked may be ready.
	homeUnfinishedPatience = time.Second
	// homeOldest is the oldest screen that may be shown while a new one is built.
	homeOldest = 6 * time.Hour
)

// homeShape is one kind of Home request: its cache key and how to build it.
type homeShape struct {
	key, route string
	build      homeBuildFunc
	last       *homeEntry // the stored screen, whose inputs have changed since
}

// strictHomeInputs say what a viewer may or wants to see. A screen from before a
// change to one of them is never shown again. "sections" is not one of them: it
// counts every change to a title of the whole catalogue. For viewers whom such a
// change can concern it counts as "titles" (homeStamps).
var strictHomeInputs = []string{"policy", "restricted", "viewer rules", "grants", "accounts", "account", "delegated", "libraries",
	"safety", "hidden", "not interested", "settings", "rights", "titles"}

// ownHomeInputs are the other changes that somebody made and looks for.
var ownHomeInputs = []string{"watched", "pending watch", "watchlist", "favorites", "playlists", "layout", "playing", "episode order"}

func changedAny(changed, names []string) bool {
	return slices.ContainsFunc(changed, func(name string) bool { return slices.Contains(names, name) })
}

// availabilityChecks are the checks of a stored screen that only ask whether
// titles can be played, or whether more rows are ready. Any other may be about
// what the viewer may see.
var availabilityChecks = []string{"(*Catalog).browseEvidenceRevision.", "(*Catalog).conservativeEvidenceRevision.", "(*Catalog).trackBrowseGate", "(*Expiry).responseChecks."}

// patience reports how long a request waits for a new screen before it gets
// this stored one. ok is false when it may not get it at all.
func (e *homeEntry) patience(ctx context.Context, now homeStamp) (wait time.Duration, ok bool) {
	if e.hard.rights != now.rights || e.hard.titles != now.titles || e.outcome != homeComplete || time.Since(e.builtAt) > homeOldest {
		return 0, false
	}
	changed := changedHomeInputs(e.hard, now, e.pluginItems)
	failed := e.checks.Failed(ctx)
	only := func(names ...string) bool {
		return !slices.ContainsFunc(failed, func(check string) bool {
			return !slices.ContainsFunc(names, func(name string) bool { return strings.Contains(check, name) })
		})
	}
	switch {
	case changedAny(changed, strictHomeInputs), !only(availabilityChecks...):
		return 0, false
	case changedAny(changed, ownHomeInputs):
		return homeOwnPatience, true
	case len(changed) == 0 && len(failed) != 0 && only("(*Expiry).responseChecks."):
		return homeUnfinishedPatience, true
	}
	return homePatience, true
}

// sameInputs reports a screen built from the inputs of now, but for the
// recommendations and plugin sync: one that is on its way is the newest there is.
func (s homeStamp) sameInputs(now homeStamp) bool {
	return s.authorization == now.authorization && s.sectionCatalogue == now.sectionCatalogue
}

// homeWork builds one screen for the clients that wait for it. It belongs to
// the server: a request that runs out of time leaves it running, and the next
// one of the same shape waits for the same build instead of beginning again.
type homeWork struct {
	hard    homeStamp
	cancel  context.CancelFunc
	waiting int // guarded by homeCache.mu
	done    chan struct{}

	// Written before done closes.
	e          *homeEntry
	b          homeBuild
	err        error // the screen could not be built or encoded
	versionErr error
	revoked    bool // the viewer's rights changed while it was built
	// once: a title changed somewhere while it was built for a viewer with
	// limits. Those who already waited get it, and nobody after them.
	once bool
	took time.Duration
	// submitRatings runs once, after the first response.
	submitRatings func()
}

// serveHomeBuild answers a request whose screen is not stored.
func (s *Server) serveHomeBuild(w http.ResponseWriter, r *http.Request, shape homeShape, rev frontend.HomeRevision, hard homeStamp, soft string) {
	ctx := r.Context()
	pr := FromContext(ctx)
	// The build takes an admission of its own.
	frontend.ReleaseCatalogueViewer(ctx)
	var patience <-chan time.Time
	last := shape.last
	if last != nil {
		if wait, ok := last.patience(ctx, hard); ok {
			timer := time.NewTimer(wait)
			defer timer.Stop()
			patience = timer.C
		}
	}
	restamp := func() (err error) {
		fresh := reqmemo.Detach(ctx)
		if rev, _, err = s.homeRevision(fresh, pr.User); err == nil {
			hard, soft = s.homeResponseStamps(fresh, pr, rev, shape.route)
		}
		return err
	}
	var work *homeWork
	for {
		work = s.homeWork(r, shape, rev, hard, soft)
		if work == nil {
			writeHTTPError(w, http.StatusServiceUnavailable) // closing
			return
		}
		select {
		case <-work.done:
			s.leaveHomeWork(work)
		case <-patience:
			patience = nil
			s.leaveHomeWork(work)
			// Rights may have changed while the request waited.
			if err := restamp(); err != nil {
				s.writeErr(w, r, err)
				return
			}
			if _, ok := last.patience(ctx, hard); !ok {
				continue
			}
			if last.partial {
				writeHomePartialHeaders(w)
			}
			s.writeHomeEntry(w, r, last)
			return
		case <-ctx.Done():
			s.leaveHomeWork(work)
			return
		}
		if !work.revoked {
			if work.hard.sameInputs(hard) || work.took >= homePatience {
				break
			}
			continue // it began before a change this request must see
		}
		// What this viewer may see changed meanwhile. Nobody gets that screen.
		if err := restamp(); err != nil {
			s.writeErr(w, r, err)
			return
		}
	}
	e, b := work.e, work.b
	pr.versionErr = work.versionErr
	if b.err != nil {
		writePluginShelfError(w, b.err)
		return
	}
	if errors.Is(work.err, context.Canceled) || errors.Is(work.err, context.DeadlineExceeded) {
		w.Header().Set("Retry-After", "1")
		writeHTTPError(w, http.StatusServiceUnavailable)
		return
	}
	if work.err != nil {
		s.log.Error("build Home", "path", r.URL.Path, "err", work.err)
		writeHTTPError(w, http.StatusInternalServerError)
		return
	}
	publishHomePartial(r, e.body)
	if b.skipCache || b.partial || b.outcome == homeFailed || work.once {
		writeHomePartialHeaders(w)
	}
	if s.writeHomeEntry(w, r, e) {
		work.submitRatings()
	}
}

func (s *Server) writeHomeEntry(w http.ResponseWriter, r *http.Request, e *homeEntry) bool {
	pr := FromContext(r.Context())
	written := s.writeBody(w, r, http.StatusOK, e.body, e.gz, e.offset, e.total)
	s.recordCompactImpressions(pr, s.hubContext(pr, e.section), e.impressions)
	s.warmKey(r.Context(), pr, e.warm)
	return written
}

// homeWork returns the running build of this shape, or starts one. It returns
// nil when the server is closing.
func (s *Server) homeWork(r *http.Request, shape homeShape, rev frontend.HomeRevision, hard homeStamp, soft string) *homeWork {
	c := s.homeCache()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return nil
	}
	if work := c.builds[shape.key]; work != nil {
		// A newer model or plugin sync does not count here: the screen on its
		// way is the newest there is, and the next request sees the change.
		// Neither does another change that leaves the viewer's rights alone: on
		// a slow disk one comes during every build, and none would ever finish.
		if !changedAny(changedHomeInputs(work.hard, hard, false), strictHomeInputs) {
			work.waiting++
			return work
		}
		if work.waiting == 0 {
			work.cancel() // nobody may be given it any more
		}
	}
	// Everything the request carried stays, but its end: the build has its own.
	pr := *FromContext(r.Context())
	if end, ok := r.Context().Deadline(); ok {
		// Only slow plugin shelves are left out in time for this request.
		if at, _ := r.Context().Value(pluginHomeDeadlineKey{}).(time.Time); end.Add(-pluginShelfHomeWriteMargin).Before(at) {
			r = r.WithContext(context.WithValue(r.Context(), pluginHomeDeadlineKey{}, end.Add(-pluginShelfHomeWriteMargin)))
		}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), homeBuildCeiling)
	ctx = perftrace.WithRequest(reqmemo.With(withRequest(ctx, &pr)), nil)
	work := &homeWork{hard: hard, cancel: cancel, waiting: 1, done: make(chan struct{}), submitRatings: func() {}}
	c.builds[shape.key] = work
	c.generation++
	tmpl, prc := detachedTemplate(r, &pr)
	entry := homeEntry{key: shape.key, route: shape.route, hard: hard, soft: soft, generation: c.generation, smallHost: frontend.SmallHostHomeRead(ctx),
		scope: frontend.SectionHubScopeFrom(ctx), build: shape.build, tmpl: tmpl, pr: prc}
	c.activity.Add()
	s.wg.Add(1)
	measured := perftrace.BeginBackgroundWork(ctx)
	go func() {
		defer s.wg.Done()
		defer measured()
		defer c.activity.Done()
		defer cancel()
		defer context.AfterFunc(s.ctx, cancel)()
		if begin := s.getHost().BeginPageBuild; begin != nil {
			defer begin()()
		}
		s.runHomeWork(ctx, work, entry, rev)
	}()
	return work
}

func (s *Server) leaveHomeWork(work *homeWork) {
	c := s.homeCache()
	c.mu.Lock()
	work.waiting--
	c.mu.Unlock()
}

// enterHomeBuild waits for one of the viewer's places, so that the many shapes one
// viewer's apps ask for leave room for others, and then for a slot.
func (c *homeCache) enterHomeBuild(ctx context.Context, viewer int64) (leave func(), err error) {
	drop := func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.viewers[viewer]--; c.viewers[viewer] == 0 {
			delete(c.viewers, viewer)
		}
	}
	poll := time.NewTicker(20 * time.Millisecond)
	defer poll.Stop()
	for {
		c.mu.Lock()
		free := c.viewers[viewer] < homeViewerBuilds
		if free {
			c.viewers[viewer]++
		}
		c.mu.Unlock()
		if free {
			break
		}
		select {
		case <-poll.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	select {
	case c.slots <- struct{}{}:
		return func() { <-c.slots; drop() }, nil
	case <-ctx.Done():
		drop()
		return nil, ctx.Err()
	}
}

func (s *Server) runHomeWork(ctx context.Context, work *homeWork, entry homeEntry, rev frontend.HomeRevision) {
	c := s.homeCache()
	started := time.Now()
	defer func() {
		// A request's panic would end only that request.
		if v := recover(); v != nil {
			work.err = fmt.Errorf("panic: %v", v)
			s.log.Error("Plex Home build panicked", "route", entry.route, "panic", v, "stack", string(debug.Stack()))
		}
		work.took = time.Since(started)
		c.mu.Lock()
		if c.builds[entry.key] == work {
			delete(c.builds, entry.key)
		}
		waiting := work.waiting
		c.mu.Unlock()
		close(work.done)
		if waiting == 0 {
			work.submitRatings()
		}
		s.log.Debug("Plex Home built", "route", entry.route, "took", work.took.Round(time.Millisecond), "waiting", waiting, "revoked", work.revoked, "err", errors.Join(work.err, work.b.err))
	}()
	pr := FromContext(ctx)
	leave, err := c.enterHomeBuild(ctx, pr.User.ID)
	if err != nil {
		work.err = err
		return
	}
	defer leave()
	ctx, release, err := frontend.AdmitCatalogueViewer(ctx, pr.User.ID)
	if err != nil {
		work.err = err
		return
	}
	defer release()
	buildCtx, expiry, cacheable := s.getHost().TrackBrowseExpiry(withSectionHubGateRevision(ctx, rev))
	r := entry.tmpl.WithContext(buildCtx)
	b := s.buildHomeScreen(r, entry.build)
	work.b, work.versionErr = b, pr.versionErr
	if b.err != nil {
		return
	}
	if err := ctx.Err(); err != nil {
		work.err = err
		return
	}
	// Building again after a change to a title somewhere would never end while
	// titles are written, so a viewer with limits gets this one, without the
	// titles they may not see any more.
	if entry.hard.titles != "" {
		now, _, err := s.homeRevision(reqmemo.Detach(ctx), pr.User)
		if err == nil {
			if hard, _ := s.homeStamps(ctx, pr, now, entry.route); hard.titles != entry.hard.titles {
				work.once = true
				err = s.dropForbiddenTitles(reqmemo.Detach(ctx), pr, b.mc)
			}
		}
		if err != nil {
			work.err = err
			return
		}
	}
	entry.pluginItems, entry.until, entry.checks = b.pluginItems, expiry.Until(), expiry.Checks()
	e, err := s.prepareHomeEntry(r, b, entry)
	if err != nil {
		work.err = err
		return
	}
	s.collectHomeEntryFacts(r, b, e)
	work.e = e
	// A stored screen is compared with the viewer's stamp whenever it is served.
	// The clients that wait for this one compared theirs before it was built.
	now, _, err := s.homeRevision(reqmemo.Detach(ctx), pr.User)
	if err == nil {
		hard, _ := s.homeStamps(ctx, pr, now, entry.route)
		work.revoked = hard.rights != entry.hard.rights
		work.once = work.once || hard.titles != entry.hard.titles
	}
	if err != nil || work.revoked {
		work.revoked = true
		return
	}
	if work.once {
		return
	}
	// Publish before the response can reach another device and before browse
	// prewarming or impression recording schedules follow-up work.
	submit := pr.versionErr == nil
	if !b.skipCache && cacheable && submit {
		submit = s.storeHome(buildCtx, e)
		if submit && b.deferredShelf {
			s.queueHomeRefresh(e.key, e)
		}
	}
	if submit {
		work.submitRatings = sync.OnceFunc(b.submitPosterRatings)
	}
}

// dropForbiddenTitles takes the titles out of a finished screen that the viewer
// may not see now. It reads them again, with the limits that hold now.
func (s *Server) dropForbiddenTitles(ctx context.Context, pr *Request, mc *model.MediaContainer) error {
	ctx = withStoredPolicy(s.exp().NoProviderWait(ctx)) // as while it was built
	var stored, plugin []frontend.RatingKey
	checked := map[frontend.RatingKey]bool{}
	allowed := map[frontend.RatingKey]bool{}
	for _, hub := range mc.Hub {
		for _, item := range hub.Metadata {
			key, err := frontend.ParseRatingKey(item.RatingKey)
			if err != nil || checked[key] {
				continue // a playlist, a channel
			}
			switch kind := key.Kind(); {
			case s.isExpKindKey(key):
				plugin = append(plugin, key)
			case kind == frontend.KindMovie, kind == frontend.KindShow, kind == frontend.KindSeason, kind == frontend.KindEpisode:
				stored = append(stored, key)
			default:
				continue
			}
			checked[key] = true
		}
	}
	if len(stored) > 0 {
		reader, ok := s.catalog().(frontend.CachedTitleBatchReader)
		if !ok {
			return frontend.ErrNotAvailable
		}
		rows, err := reader.CachedGetMany(ctx, stored)
		if err != nil {
			return err
		}
		// That read leaves out what has a file of its own but no release yet.
		// The check below still asks whether this viewer may see it.
		if owned, ok := s.catalog().(frontend.SessionTitleCatalog); ok && len(rows) < len(stored) {
			more, err := owned.SessionTitles(ctx, slices.DeleteFunc(slices.Clone(stored), func(key frontend.RatingKey) bool {
				_, found := rows[key]
				return found
			}))
			if err != nil {
				return err
			}
			all := make(map[frontend.RatingKey]frontend.Title, len(stored))
			maps.Copy(all, rows)
			maps.Copy(all, more)
			rows = all
		}
		keys := slices.Collect(maps.Keys(rows))
		titles := make([]frontend.Title, len(keys))
		for i, key := range keys {
			titles[i] = rows[key] // a merged title answers under the key asked for
		}
		ctx := s.withSeriesRows(s.withRatingBatch(ctx, pr.User, titles), pr.User, titles)
		ctx = s.visibilityCtx(ctx).PrepareTitles(ctx, pr.User, titles)
		for i, key := range keys {
			allowed[key] = s.playableTitle(ctx, pr.User, &titles[i])
		}
	}
	if len(plugin) > 0 {
		reader, ok := s.exp().(frontend.TitleBatchReader)
		if !ok {
			return frontend.ErrNotAvailable
		}
		titles, err := reader.BatchTitles(ctx, pr.User, plugin)
		if err != nil {
			return err
		}
		for i := range titles {
			allowed[titles[i].Key] = s.canSeePluginTitle(ctx, pr.User, &titles[i])
		}
	}
	hubs := mc.Hub[:0]
	for _, hub := range mc.Hub {
		kept := slices.DeleteFunc(slices.Clone(hub.Metadata), func(item model.Metadata) bool {
			key, err := frontend.ParseRatingKey(item.RatingKey)
			return err == nil && checked[key] && !allowed[key]
		})
		if gone := len(hub.Metadata) - len(kept); gone > 0 {
			if len(kept) == 0 {
				continue
			}
			hub.Metadata, hub.Size = kept, len(kept)
			if hub.TotalSize != nil {
				hub.TotalSize = model.Ptr(max(*hub.TotalSize-gone, len(kept)))
			}
		}
		hubs = append(hubs, hub)
	}
	if mc.Size == len(mc.Hub) {
		mc.Size = len(hubs)
	}
	mc.Hub = hubs
	return ctx.Err()
}
