package personalize

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/lru"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
)

const (
	libraryPoolEntries     = 24
	libraryPoolPageSize    = 240
	libraryPoolBuildBudget = time.Second
	libraryPoolRetryDelay  = time.Minute
)

type libraryPoolKey struct {
	id    core.LibraryID
	media core.MediaType
}

type libraryCandidateSource struct {
	catalogue, availability uint64
}

type libraryPoolRevision struct {
	source    libraryCandidateSource
	libraries uint64
	library   int64
	day       int
}

type libraryPool struct {
	revision libraryPoolRevision
	version  uint64
	rows     []*candRow
	recent   []core.Title
	retryAt  time.Time
}

type libraryPools struct {
	mu       sync.Mutex
	cache    *lru.Cache[libraryPoolKey, *libraryPool]
	building map[libraryPoolKey]chan struct{}
	version  uint64
}

func (e *Engine) libraryCandidateSource() libraryCandidateSource {
	var source libraryCandidateSource
	if generation := e.opts.LibraryCandidateGeneration; generation != nil {
		source.catalogue, source.availability = generation()
	} else if cat, ok := e.catalog.(interface{ WriteGeneration() uint64 }); ok {
		source.catalogue = cat.WriteGeneration()
	}
	return source
}

func (e *Engine) libraryPoolRevision(library int64) libraryPoolRevision {
	rev := libraryPoolRevision{source: e.libraryCandidateSource(), library: library, day: dayOf(e.now(), e.loc)}
	if e.opts.LibraryGeneration != nil {
		rev.libraries = e.opts.LibraryGeneration()
	}
	return rev
}

// scopedLibraryPool is shared by every viewer. Interactive home requests
// schedule missing revisions and use the existing model while they warm.
// Other callers can wait for the same bounded build.
func (e *Engine) scopedLibraryPool(ctx context.Context, id core.LibraryID, media core.MediaType, refreshBuiltin bool) (*libraryPool, bool) {
	if id <= 0 || media == "" || e.opts.BrowsePageLibrary == nil || e.opts.LibraryMembers == nil {
		return nil, false
	}
	_, revision, scoped, err := e.opts.LibraryMembers(ctx, id, nil)
	if err != nil || (!scoped && !refreshBuiltin) {
		return nil, false
	}
	key := libraryPoolKey{id: id, media: media}
	rev := e.libraryPoolRevision(revision)
	full := core.HomeNeedsFullRows(ctx)
	if !full {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, libraryPoolBuildBudget)
		defer cancel()
	}
	p := &e.libraryPools
	readyOnly := core.HomePrefersReadyRows(ctx)
	for ctx.Err() == nil {
		p.mu.Lock()
		if p.cache == nil {
			p.cache = lru.New(lru.Options[libraryPoolKey, *libraryPool]{MaxEntries: libraryPoolEntries})
			p.building = make(map[libraryPoolKey]chan struct{})
		}
		if pool, ok := p.cache.Get(key); ok && pool.revision == rev &&
			(pool.retryAt.IsZero() || !full && (readyOnly || !refreshBuiltin) && e.now().Before(pool.retryAt)) {
			p.mu.Unlock()
			if !pool.retryAt.IsZero() {
				core.ReportHomeWorkPending(ctx)
			}
			return pool, true
		}
		if done := p.building[key]; done != nil {
			p.mu.Unlock()
			if readyOnly {
				core.ReportHomeWorkPending(ctx)
				return nil, true
			}
			select {
			case <-done:
				// The revision may have changed while we waited. The next
				// request will build it; avoid rebuilding twice in this one.
				if rev != e.libraryPoolRevision(revision) {
					return nil, true
				}
			case <-ctx.Done():
				core.ReportHomeWorkPending(ctx)
				return nil, true
			}
			continue
		}
		if len(p.building) >= 2 {
			if full {
				// Wait for room without increasing the shared pool build cap.
				var freed <-chan struct{}
				for _, running := range p.building {
					freed = running
					break
				}
				p.mu.Unlock()
				select {
				case <-freed:
					continue
				case <-ctx.Done():
					core.ReportHomeWorkPending(ctx)
					return nil, true
				}
			}
			p.mu.Unlock()
			core.ReportHomeWorkPending(ctx)
			return nil, true
		}
		done := make(chan struct{})
		p.building[key] = done
		p.mu.Unlock()

		if readyOnly {
			core.ReportHomeWorkPending(ctx)
			e.mu.Lock()
			if e.closed {
				e.mu.Unlock()
				p.mu.Lock()
				delete(p.building, key)
				close(done)
				p.mu.Unlock()
				return nil, true
			}
			e.wg.Add(1)
			e.mu.Unlock()
			go func() {
				defer e.wg.Done()
				work, cancel := context.WithTimeout(e.ctx, libraryPoolBuildBudget)
				defer cancel()
				e.finishLibraryPool(work, key, rev, done, refreshBuiltin)
			}()
			return nil, true
		}
		pool := e.finishLibraryPool(ctx, key, rev, done, refreshBuiltin)
		if pool == nil || !pool.retryAt.IsZero() {
			core.ReportHomeWorkPending(ctx)
		}
		return pool, true
	}
	return nil, true
}

func (e *Engine) finishLibraryPool(ctx context.Context, key libraryPoolKey, rev libraryPoolRevision, done chan struct{}, refreshBuiltin bool) *libraryPool {
	pool := e.buildLibraryPool(ctx, key, refreshBuiltin)
	p := &e.libraryPools
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.building, key)
	close(done)
	if rev != e.libraryPoolRevision(rev.library) {
		return nil
	}
	p.version++
	pool.revision, pool.version = rev, p.version
	if ctx.Err() == nil {
		p.cache.Add(key, pool)
	} else if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		// Share completed windows during backoff instead of retrying on
		// each request during a cold startup burst.
		pool.retryAt = e.now().Add(libraryPoolRetryDelay)
		p.cache.Add(key, pool)
	}
	return pool
}

type libraryWindows struct {
	popular, rated, released []core.Title
	trends                   map[string][]core.Title
}

func (e *Engine) buildLibraryPool(ctx context.Context, key libraryPoolKey, refreshBuiltin bool) *libraryPool {
	ctx = core.WithSearchLocalOnly(core.WithLocalResponse(core.WithoutCatalogViewer(ctx)))
	now := e.now()
	pool := &libraryPool{}
	read := func(sort core.SortOrder, f core.Filter) []core.Title {
		if ctx.Err() != nil {
			return nil
		}
		f.Type = key.media
		limit := libraryPoolPageSize
		if refreshBuiltin && sort == core.SortReleased {
			limit = 400
		}
		page, err := e.opts.BrowsePageLibrary(ctx, key.id, core.BrowseQuery{
			Filter: f, Sort: sort, Desc: true, Limit: limit, NoTotal: true,
		})
		if err != nil {
			pool.retryAt = now.Add(libraryPoolRetryDelay)
			return nil
		}
		return page.Items
	}
	// Exactly four browse windows at most. Generators below run against
	// these slices and cannot introduce another query shape.
	released := read(core.SortReleased, core.Filter{})
	pool.recent = read(core.SortAdded, core.Filter{KnownAddedDate: true})
	windows := &libraryWindows{
		popular:  read(core.SortPopularity, core.Filter{}),
		rated:    read(core.SortPopularity, core.Filter{MinRating: 7}),
		released: released,
		trends:   make(map[string][]core.Title, 2),
	}
	b := &builder{
		e: e, ctx: ctx, now: now, generic: true, library: key.id, media: key.media, libraryWindows: windows,
		taste: buildTaste(tasteInput{now: now, loc: e.loc}),
		memo:  map[string][]core.Title{}, fits: map[core.RatingKey]fitMemo{},
	}
	// Up to two point reads of stored charts (at most 200 candidates each),
	// with bounded title hydration and one membership batch per chart.
	if source, ok := e.catalog.(interface {
		CachedTrend(context.Context, string, core.MediaType) ([]core.Title, error)
	}); ok {
		for _, name := range []string{"trending_week", "trending_day"} {
			if ctx.Err() != nil {
				break
			}
			titles, err := source.CachedTrend(ctx, name, key.media)
			if err == nil {
				windows.trends[name], err = b.scopeStoredTitles(titles)
			}
			if err != nil {
				pool.retryAt = now.Add(libraryPoolRetryDelay)
			}
		}
	}
	for _, gen := range generators {
		switch gen.kind {
		case KindTop10Today, KindPopular, KindTopRated, KindNewReleases, KindHiddenGems,
			KindShowcase, KindTrending, KindTrendingTaste:
		case KindAcclaimed:
			if key.media != core.TypeMovie {
				continue
			}
		case KindStartNew, KindBinge, KindLimited, KindAiringTaste:
			if key.media != core.TypeShow {
				continue
			}
		default:
			// Personal generators continue to run in the viewer's warm
			// model build, with their usual sources and taste evidence.
			continue
		}
		pool.rows = append(pool.rows, e.runGenerator(gen, b)...)
	}
	return pool
}

func (e *Engine) libraryCandidates(ctx context.Context, user *core.User, section core.MediaType, hc core.HubContext, model *userModel) (*userModel, uint64, string) {
	if hc.HomeScoped {
		return model, 0, ""
	}
	id := core.LibraryID(hc.SectionID)
	refreshBuiltin := false
	if e.opts.LibraryCandidateGeneration != nil && core.IsBuiltinLibrary(id) {
		source := e.libraryCandidateSource()
		if model != nil && !model.generic && !model.degraded {
			// Catalogue writes after model selection must not cause a warm
			// page to suddenly borrow cold candidates mid-minute. Availability
			// changes still refresh candidates as soon as they are published.
			e.mu.Lock()
			selected, ok := e.pageModels[user.ID]
			e.mu.Unlock()
			if ok && selected.model != nil && selected.model.version == model.version && selected.minute == hc.Now.Unix()/60 {
				source.catalogue = selected.libraryCatalogue
			}
		}
		refreshBuiltin = model == nil || model.degraded || model.librarySource != source
	}
	pool, scoped := e.scopedLibraryPool(ctx, id, section, refreshBuiltin)
	if refreshBuiltin || scoped {
		responseexpiry.From(ctx).Depend(responseexpiry.Checks{func(context.Context) bool {
			return pool != nil && pool.retryAt.IsZero()
		}})
	}
	if pool == nil || len(pool.rows) == 0 {
		return model, 0, ""
	}
	if model == nil {
		model = &userModel{user: *user, generic: true, taste: buildTaste(tasteInput{now: hc.Now, loc: e.loc})}
	}
	supplements, watched := e.libraryViewerRows(ctx, user, model, pool.rows)
	index := make(map[string]*candRow, len(supplements))
	for _, row := range supplements {
		index[row.id] = row
	}
	out := *model
	out.rows = slices.Clone(model.rows)
	for i, original := range out.rows {
		if local := index[original.id]; local != nil {
			out.rows[i] = mergeLibraryRow(original, local, section)
			delete(index, original.id)
		}
	}
	for _, row := range supplements {
		if index[row.id] != nil {
			out.rows = append(out.rows, row)
		}
	}
	return &out, pool.version, watched
}

// Apply the viewer's history and taste to borrowed candidates before handing
// them to the usual availability, membership, safety and presentation gates.
func (e *Engine) libraryViewerRows(ctx context.Context, user *core.User, model *userModel, rows []*candRow) ([]*candRow, string) {
	var keys []core.RatingKey
	titles := map[core.RatingKey]core.Title{}
	for _, row := range rows {
		for _, title := range row.candidateTitles(nil) {
			if _, seen := titles[title.Key]; !seen {
				keys = append(keys, title.Key)
				titles[title.Key] = title
			}
		}
	}
	var statuses map[core.RatingKey]core.WatchStatus
	if e.state != nil && user.ID > 0 {
		var err error
		statuses, err = e.state.GetMany(ctx, user.ID, keys)
		if err != nil {
			return nil, ""
		}
	}
	var blocked []core.RatingKey
	fits := make(map[core.RatingKey]float64, len(keys))
	for _, key := range keys {
		title, status := titles[key], statuses[key]
		if status.ViewCount != 0 || status.ViewOffset != 0 || e.opts.Allowed != nil && !e.opts.Allowed(user, &title) {
			blocked = append(blocked, key)
			continue
		}
		fits[key], _ = model.taste.Fit(&title)
	}
	slices.Sort(blocked)
	filter := func(items []candItem) []candItem {
		out := make([]candItem, 0, len(items))
		for _, item := range items {
			fit, allowed := fits[item.t.Key]
			if !allowed {
				continue
			}
			item.fit = fit
			item.base += 0.2 * item.fit
			out = append(out, item)
		}
		return out
	}
	out := make([]*candRow, 0, len(rows))
	for _, row := range rows {
		c := *row
		c.items, c.typed = filter(row.items), nil
		if row.relaxed != nil {
			c.relaxed, c.relaxedTyped = filter(row.relaxed), nil
		}
		out = append(out, &c)
	}
	return out, "|" + fmt.Sprint(blocked)
}

func mergeLibraryRow(original, local *candRow, section core.MediaType) *candRow {
	items := func(row *candRow, relaxed bool) []candItem {
		pool, typed := row.items, row.typed
		if relaxed && row.relaxed != nil {
			pool, typed = row.relaxed, row.relaxedTyped
		}
		if own, ok := typed[section]; ok {
			return own
		}
		return pool
	}
	merge := func(relaxed bool) []candItem {
		warm, scoped := items(original, relaxed), items(local, relaxed)
		// Preserve the warm model's taste score when both pools have a title.
		first, second := warm, scoped
		out := make([]candItem, 0, len(first)+len(second))
		seen := make(map[core.RatingKey]bool, cap(out))
		for _, pool := range [][]candItem{first, second} {
			for _, item := range pool {
				if !seen[item.t.Key] {
					out = append(out, item)
					seen[item.t.Key] = true
				}
			}
		}
		return out
	}
	row := *original
	row.items, row.typed = merge(false), nil
	if original.relaxed != nil || local.relaxed != nil {
		row.relaxed, row.relaxedTyped = merge(true), nil
	}
	return &row
}
