package mediabrowser

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
)

// libraryCounter is the indexed library size. The view list must not browse
// or hydrate titles to learn it.
type libraryCounter interface {
	LibraryCount(context.Context, *frontend.Viewer, string) (int, error)
}

type indexedLibraryCounter interface {
	IndexedLibraryCount(context.Context, *frontend.Viewer, string) (int, error)
}

type viewFactGen struct {
	catalog      uint64
	libraries    uint64
	kindSync     uint64
	availability uint64
	rights       viewFactRights
}

// viewFactRights is what says which titles a viewer may see, beside the limits in
// the key. A number from before a change of it is not shown again, nor for a while.
type viewFactRights struct {
	libraries, accounts, grants, safety, config uint64
	rules                                       string
}

type viewFact struct {
	gen    viewFactGen
	count  int
	until  time.Time
	checks responseexpiry.Checks
	keep   bool // it holds beyond the page it was counted for
}

type viewFactKey struct {
	viewer   int64
	view     string
	rating   string
	sections string
}

// viewFactCacheLimit bounds remembered (viewer, view) counts. Entries
// are keyed by viewer, view, rating and section set, so without a cap
// the map grows with every distinct combination ever browsed and is
// never pruned (a stale generation only replaces its own key).
const viewFactCacheLimit = 4096

type viewFactCache struct {
	mu     sync.Mutex
	m      map[viewFactKey]viewFact
	counts map[viewFactKey]*viewCount
	// Whoever counts holds a place: one of front while somebody waits for the
	// number, and the one behind otherwise.
	front, behind chan struct{}
	listPatience  time.Duration // listTotalPatience if zero
}

// viewCount is the one count of a library for a viewer that is asked for or under
// way, whatever has changed in the catalogue since it was.
type viewCount struct {
	viewer  int64
	waiting atomic.Int32  // people who wait for it; changed under viewFactCache.mu
	missed  bool          // a page went out without it
	place   chan struct{} // the one it holds
	yield   func()        // ends the statement that lost its place
	moved   chan struct{} // tells it to look at waiting again
	done    chan struct{} // closed once fact and ok are set
	fact    viewFact
	ok      bool
}

const (
	// viewCountPatience is how long a list of libraries waits for all its numbers.
	// On a large library nobody has opened yet one count can take many seconds.
	viewCountPatience = 500 * time.Millisecond
	// listTotalPatience is how long the first page of a list waits for its exact total
	// when there is none from before. An app that trusts the first total and is told too
	// few loses titles for good; a slow first page loses nothing.
	listTotalPatience = 3 * time.Second
	// viewCountLimit ends a count behind a page that never gets its turn.
	viewCountLimit = 5 * time.Minute
	// viewCountPlaces is how many are counted at once for people who wait. Each
	// holds a database connection.
	viewCountPlaces = 2
)

func (i *instance) fillJellyfinViewFacts(r *http.Request, viewer *frontend.Viewer, viewID string, item map[string]any) {
	if r == nil || item == nil {
		return
	}
	if count, ok := i.promptLibraryCount(r.Context(), viewer, viewID); ok {
		item["ChildCount"] = count
	}
}

// promptLibraryCount is cachedLibraryCount for a page that can go out without the
// number. All libraries of a page have viewCountPatience together. A count that
// takes longer goes on behind the page, where it stands back for everybody who
// waits for one, and the page says that it lacks something. The last number that
// is known stands in for it.
func (i *instance) promptLibraryCount(ctx context.Context, viewer *frontend.Viewer, viewID string) (int, bool) {
	return i.libraryCountWithin(ctx, viewer, viewID, viewCountPatience)
}

// libraryCountWithin is promptLibraryCount with another patience for a number that has
// never been counted under the viewer's rights of now.
func (i *instance) libraryCountWithin(ctx context.Context, viewer *frontend.Viewer, viewID string, first time.Duration) (int, bool) {
	if i == nil || viewer == nil || i.host.Experience == nil {
		return 0, false
	}
	key, gen, cacheable := i.viewFactKey(ctx, viewer, viewID)
	if !cacheable || frontend.SmallHostHomeRead(ctx) {
		return i.cachedLibraryCount(ctx, viewer, viewID)
	}
	last, known := i.views.get(key)
	if known && last.gen == gen && responseexpiry.Valid(last.until, i.host.BrowseClock()) && last.checks.Valid(ctx) {
		return i.useViewFact(ctx, last), true
	}
	stands := func() bool { // the last number may be shown meanwhile
		return known && last.gen.rights == gen.rights && last.gen.libraries == gen.libraries
	}
	wait := first
	if stands() {
		wait = viewCountPatience
	}
	until, _ := reqmemo.Do(ctx, "mediabrowser:library-counts-until:"+wait.String(), func() (time.Time, error) {
		return time.Now().Add(wait), nil
	})
	patience, stop := context.WithDeadline(ctx, until)
	defer stop()
	// The count that is under way can be from before a change. It is asked for once more then.
	for range 2 {
		count := i.countLibrary(ctx, viewer, viewID, key)
		if count == nil {
			return 0, false
		}
		select {
		case <-count.done:
		case <-patience.Done():
		}
		if !i.leaveCount(count) {
			responseexpiry.From(ctx).MarkPartial()
			break
		}
		if !count.ok {
			return 0, false
		}
		if count.fact.gen == gen {
			return i.useViewFact(ctx, count.fact), true
		}
		last, known = count.fact, true
	}
	if stands() {
		return last.count, true
	}
	return 0, false
}

// libraryTotal is the total of a page of a whole library. Where no total of the
// viewer's titles is kept, as for a share with labels or ratings of its own, a page
// counts no further than some hundred titles beyond its end, and an app that trusts
// the first total never shows the rest. The library's own number stands there instead.
func (i *instance) libraryTotal(ctx context.Context, viewer *frontend.Viewer, viewID string, q frontend.ItemQuery, page frontend.Page) int {
	if page.TotalExact || !i.wholeLibrary(ctx, viewer, viewID, q) {
		return page.Total
	}
	end := max(q.Offset, 0) + len(page.Items)
	if (len(page.Items) > 0 || q.Offset > 0) && len(page.Items) < q.Limit && page.Total <= end {
		return page.Total // the last page knows it, and an empty one behind it
	}
	patience := i.views.listPatience
	if patience == 0 {
		patience = listTotalPatience
	}
	count, ok := i.libraryCountWithin(ctx, viewer, viewID, patience)
	if !ok {
		return page.Total
	}
	return max(count, page.Total)
}

// wholeLibrary reports a list of all films or series of a library, in any order. A
// condition that is added to the query later is a filter until it is named here.
func (i *instance) wholeLibrary(ctx context.Context, viewer *frontend.Viewer, viewID string, q frontend.ItemQuery) bool {
	views, err := i.host.Experience.Views(ctx, viewer)
	if err != nil {
		return false
	}
	at := slices.IndexFunc(views, func(view frontend.View) bool { return view.ID == viewID })
	if at < 0 || views[at].PluginID != "" || views[at].KindKey != "" {
		return false
	}
	films, series := slices.Contains(q.Types, frontend.TypeMovie), slices.Contains(q.Types, frontend.TypeShow)
	for _, typ := range q.Types {
		if typ != frontend.TypeMovie && typ != frontend.TypeShow {
			return false
		}
	}
	switch views[at].Type {
	case frontend.TypeMovie:
		if len(q.Types) > 0 && !films {
			return false
		}
	case frontend.TypeShow:
		// Without a type a recursive list has the seasons and episodes, too.
		if !series && (len(q.Types) > 0 || q.Recursive) {
			return false
		}
	case "":
		if !(films && series) && (len(q.Types) > 0 || q.Recursive) {
			return false
		}
	default:
		return false
	}
	q.Types, q.Recursive, q.Offset, q.Limit = nil, false, 0, 0
	q.Sort, q.Desc, q.SeriesTitleSort, q.EpisodeTitleTieBreak, q.PersonalRankSort = "", false, false, false, false
	q.MediaBrowserTypes, q.IndexedOnly, q.SeekOnly = false, false, false
	return reflect.DeepEqual(q, frontend.ItemQuery{})
}

func (i *instance) useViewFact(ctx context.Context, fact viewFact) int {
	responseexpiry.Note(ctx, fact.until)
	responseexpiry.From(ctx).Depend(fact.checks)
	return fact.count
}

// countLibrary waits, until leaveCount, for the count that is under way or a new one.
// It doesn't end with the request. Nil means that the server stops.
func (i *instance) countLibrary(ctx context.Context, viewer *frontend.Viewer, viewID string, key viewFactKey) *viewCount {
	views := &i.views
	views.mu.Lock()
	defer views.mu.Unlock()
	if count := views.counts[key]; count != nil {
		count.waiting.Add(1)
		count.look()
		return count
	}
	if views.counts == nil {
		views.counts = map[viewFactKey]*viewCount{}
		views.front, views.behind = make(chan struct{}, viewCountPlaces), make(chan struct{}, 1)
	}
	count := &viewCount{viewer: viewer.ID, moved: make(chan struct{}, 1), done: make(chan struct{})}
	count.waiting.Store(1)
	base := frontend.WithRequestMemo(reqmemo.Detach(context.WithoutCancel(ctx)))
	if !i.startBackground(func(life context.Context) {
		ctx, cancel := context.WithTimeout(base, viewCountLimit)
		defer cancel()
		defer context.AfterFunc(life, cancel)()
		for again := true; again; {
			again = i.countInPlace(ctx, count, viewer, viewID)
		}
		views.mu.Lock()
		if count.ok && count.fact.keep {
			views.storeLocked(key, count.fact)
		}
		delete(views.counts, key)
		settled := count.missed
		for _, other := range views.counts {
			if settled && other.missed && other.viewer == count.viewer {
				settled = false // the last one of this viewer tells it
			}
		}
		close(count.done)
		views.mu.Unlock()
		if settled {
			frontend.HomeWorkSettled() // pages without it can be made again
		}
	}) {
		return nil
	}
	views.counts[key] = count
	return count
}

// leaveCount ends the wait for a count and reports whether it is there. If it isn't, the
// page goes out without it, and once nobody waits any more the count goes on in the place
// behind. When another one has that, it gives up its connection and waits for its turn.
func (i *instance) leaveCount(count *viewCount) bool {
	views := &i.views
	views.mu.Lock()
	defer views.mu.Unlock()
	left := count.waiting.Add(-1)
	select {
	case <-count.done:
		return true
	default:
	}
	count.missed = true
	if left == 0 {
		if count.place == views.front && count.place != nil {
			select {
			case views.behind <- struct{}{}:
				<-views.front
				count.place = views.behind
			default:
				count.yield()
			}
		}
		count.look()
	}
	return false
}

func (count *viewCount) look() {
	select {
	case count.moved <- struct{}{}:
	default:
	}
}

// countInPlace waits for a place and counts. It reports true when the count lost its place.
func (i *instance) countInPlace(ctx context.Context, count *viewCount, viewer *frontend.Viewer, viewID string) bool {
	views := &i.views
	attempt, yield := context.WithCancel(ctx)
	defer yield()
	for held := false; !held; {
		place := views.behind
		if count.waiting.Load() > 0 {
			place = views.front
		}
		select {
		case place <- struct{}{}:
			views.mu.Lock()
			if held = place == views.behind || count.waiting.Load() > 0; held {
				count.place, count.yield = place, yield
			} else {
				<-place // they have gone in this moment
			}
			views.mu.Unlock()
		case <-count.moved:
		case <-ctx.Done():
			return false
		}
	}
	_, gen, _ := i.viewFactKey(attempt, viewer, viewID)
	read, expiry := i.host.TrackScopedBrowseExpiry(frontend.WithCountBehindPage(attempt, func() bool { return count.waiting.Load() > 0 }))
	fact, ok := i.readLibraryCount(read, viewer, viewID, gen, expiry)
	fact.keep = ok && responseexpiry.Valid(fact.until, i.host.BrowseClock()) && fact.checks.Valid(read)
	views.mu.Lock()
	<-count.place
	count.place, count.yield = nil, nil
	views.mu.Unlock()
	if !fact.keep && attempt.Err() != nil && ctx.Err() == nil {
		return true
	}
	count.fact, count.ok = fact, ok
	return false
}

func (i *instance) libraryCounter() func(context.Context, *frontend.Viewer, string) (int, error) {
	if ic, ok := i.host.Experience.(indexedLibraryCounter); ok {
		return ic.IndexedLibraryCount
	}
	if lc, ok := i.host.Experience.(libraryCounter); ok {
		return lc.LibraryCount
	}
	return nil
}

func (i *instance) readLibraryCount(ctx context.Context, viewer *frontend.Viewer, viewID string, gen viewFactGen, expiry *responseexpiry.Expiry) (viewFact, bool) {
	counter := i.libraryCounter()
	if counter == nil {
		return viewFact{}, false
	}
	// A cold count uses the same published catalogue snapshot as list pages.
	// Resolving a folder must not refresh its catalogue source inline.
	ctx = frontend.WithPublishedAvailability(i.host.Experience.NoProviderWait(ctx))
	n, err := counter(ctx, viewer, viewID)
	if err != nil {
		return viewFact{}, false
	}
	until, err := expiry.Resolve(ctx)
	if err != nil {
		until = responseexpiry.Never
	}
	return viewFact{gen: gen, count: n, until: until, checks: expiry.Checks()}, true
}

func (i *instance) cachedLibraryCount(ctx context.Context, viewer *frontend.Viewer, viewID string) (int, bool) {
	if i == nil || viewer == nil || i.host.Experience == nil {
		return 0, false
	}
	key, gen, cacheable := i.viewFactKey(ctx, viewer, viewID)
	cachedOnly := frontend.SmallHostHomeRead(ctx)
	if cacheable {
		if fact, hit := i.views.get(key); hit && fact.gen == gen &&
			responseexpiry.Valid(fact.until, i.host.BrowseClock()) &&
			(!cachedOnly || len(fact.checks) == 0) && fact.checks.Valid(ctx) {
			return i.useViewFact(ctx, fact), true
		}
	}
	if cachedOnly {
		return 0, false
	}
	var expiry *responseexpiry.Expiry
	if responseexpiry.From(ctx) != nil {
		var merge func()
		ctx, expiry, merge = responseexpiry.Fork(ctx)
		defer merge()
	} else {
		ctx, expiry = i.host.TrackScopedBrowseExpiry(ctx)
	}
	fact, ok := i.readLibraryCount(ctx, viewer, viewID, gen, expiry)
	if !ok {
		return 0, false
	}
	if cacheable && responseexpiry.Valid(fact.until, i.host.BrowseClock()) && fact.checks.Valid(ctx) {
		i.views.store(key, fact)
	}
	return fact.count, true
}

func (c *viewFactCache) get(key viewFactKey) (viewFact, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fact, ok := c.m[key]
	return fact, ok
}

func (c *viewFactCache) store(key viewFactKey, fact viewFact) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.storeLocked(key, fact)
}

func (c *viewFactCache) storeLocked(key viewFactKey, fact viewFact) {
	if c.m == nil {
		c.m = map[viewFactKey]viewFact{}
	}
	if _, exists := c.m[key]; !exists && len(c.m) >= viewFactCacheLimit {
		// Counts are cheap to recompute and generation-checked on
		// read, so dropping the whole map when full is safe.
		clear(c.m)
	}
	c.m[key] = fact
}

func (i *instance) viewFactKey(ctx context.Context, viewer *frontend.Viewer, viewID string) (viewFactKey, viewFactGen, bool) {
	if i.host.PageFreshness == nil || viewer == nil {
		return viewFactKey{}, viewFactGen{}, false
	}
	rules, err := reqmemo.Do(ctx, fmt.Sprintf("mediabrowser:viewer-rules:%d", viewer.ID), func() (string, error) {
		source, ok := i.host.Experience.(interface {
			HomeRevision(context.Context, *frontend.Viewer) (frontend.HomeRevision, bool, error)
		})
		if !ok {
			return "", nil
		}
		revision, _, err := source.HomeRevision(ctx, viewer)
		return revision.ViewerVisibility + "|" + revision.ViewerHidden, err
	})
	if err != nil {
		return viewFactKey{}, viewFactGen{}, false
	}
	sections := append([]frontend.LibraryID(nil), viewer.AllowedLibraries...)
	slices.Sort(sections)
	f := i.host.PageFreshness()
	return viewFactKey{viewer: viewer.ID, view: viewID, rating: viewer.MaxContentRating, sections: fmt.Sprint(sections)}, viewFactGen{catalog: f.Catalog, libraries: f.Libraries, kindSync: f.KindSync, availability: f.Availability,
		rights: viewFactRights{libraries: f.LibraryRights, accounts: f.AccountAccess, grants: f.Grants, safety: f.Safety, config: f.Config, rules: rules}}, true
}
