package personalize

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/homefilter"
)

// genreRows reads a page's Popular, Top Rated and New Releases rows with a
// genre from the titles of that genre. The general rows hold only the few of
// them that are among the first of all genres. One reader serves a page.
type genreRows struct {
	e        *Engine
	ctx      context.Context
	user     core.User
	taste    *Taste
	builders map[genreScope]*builder
}

type genreScope struct {
	library core.LibraryID
	media   core.MediaType
}

func (e *Engine) genreRows(ctx context.Context, user *core.User, m *userModel) *genreRows {
	// The section a page is asked for does not narrow lists that others share.
	ctx = core.WithoutLibraryVisibilityScope(core.WithCatalogViewer(ctx, user))
	g := &genreRows{e: e, ctx: core.WithSearchLocalOnly(core.WithLocalResponse(ctx)), builders: map[genreScope]*builder{}}
	if user != nil {
		g.user = *user
	}
	if m != nil {
		g.taste = m.taste
	}
	return g
}

// row is the pool of a page row over one library, or over the whole catalogue
// for a library without an ID. It is nil for a row that has no genre or draws
// on a list, and when its titles cannot be read.
func (g *genreRows) row(src core.RowSource, lib core.PageLibrary) *pageRowBase {
	genre := strings.TrimSpace(src.Param("genre", ""))
	if genre == "" || lib.Plugin != "" || g.e.catalog == nil {
		return nil
	}
	q := core.BrowseQuery{Sort: core.SortPopularity, Desc: true, Limit: libraryPoolPageSize, GenreWindow: true}
	switch src.Kind {
	case KindPopular:
	case KindTopRated:
		q.Filter.MinRating = 7
	case KindNewReleases:
		q.Sort, q.Filter.KnownAddedDate = core.SortReleased, true
		// Whole days keep the query the same for everyone who shares it.
		from := g.e.now().Truncate(24*time.Hour).AddDate(0, 0, -recentDays)
		q.Filter.ReleasedFilters = []core.DateFilter{{Op: ">=", Unix: from.Unix()}}
	default:
		return nil
	}
	media := lib.MediaType
	if media != core.TypeMovie && media != core.TypeShow {
		media = ""
	}
	b := g.builder(genreScope{lib.ID, media})
	b.sourceFailed = false
	titles := g.visible(b, b.both(func(t core.MediaType) []core.Title {
		q := q
		q.Filter.Type = t
		return b.inGenre(q, genre)
	}))
	b.loadStatuses(titles)
	for key, ws := range b.statuses {
		if !ws.LastViewedAt.IsZero() {
			b.touched[tasteKey(key)] = true
		}
	}
	var c *candRow
	switch src.Kind {
	case KindPopular:
		c = b.orderedRow(KindPopular, "popular", "Popular", "Popular right now", "Popular right now", titles)
	case KindTopRated:
		c = b.topRatedRow(titles)
	default:
		c = b.newReleasesRow(titles)
	}
	if b.sourceFailed {
		return nil
	}
	base := &pageRowBase{kind: c.kind, title: c.title, reason: c.reason, items: c.items, typed: c.typed, keepOrder: c.keepOrder, source: c.source, genre: genre}
	if c.relaxed != nil {
		base.items, base.typed = c.relaxed, c.relaxedTyped
	}
	return base
}

func (g *genreRows) builder(scope genreScope) *builder {
	if scope.library != 0 && g.e.opts.BrowsePageLibrary == nil {
		scope.library = 0
	}
	b := g.builders[scope]
	if b != nil {
		return b
	}
	b = &builder{
		e: g.e, ctx: g.ctx, user: g.user, generic: g.user.ID <= 0, stored: true, taste: g.taste, now: g.e.now(),
		library: scope.library, media: scope.media, touched: map[core.RatingKey]bool{}, statuses: map[core.RatingKey]core.WatchStatus{},
		memo: map[string][]core.Title{}, fits: map[core.RatingKey]fitMemo{},
	}
	g.builders[scope] = b
	if core.IsBuiltinLibrary(scope.library) {
		// Its titles are the catalogue's, whose floors the models share.
		b.fl = g.builder(genreScope{0, scope.media}).floors()
	}
	b.lightFloors = b.sharedBrowseKey(core.BrowseQuery{}) == "" || b.library != 0
	return b
}

// visible drops what the viewer may not see before the row is cut to size.
func (g *genreRows) visible(b *builder, titles []core.Title) []core.Title {
	allowed := g.e.policyFor(g.ctx, &g.user, titles)
	var available map[core.RatingKey]bool
	if b.library == 0 && g.e.opts.FilterAvailable != nil {
		available = homefilter.Allowed(g.ctx, titles, g.e.opts.FilterAvailable)
	}
	return slices.DeleteFunc(titles, func(t core.Title) bool {
		return allowed != nil && !allowed(&t) || available != nil && !available[t.Key]
	})
}

// inGenre browses q within a row's genre. Anime is Ether's own class of
// titles, and the genre some sources give.
func (b *builder) inGenre(q core.BrowseQuery, genre string) []core.Title {
	q.Filter.Genres = []string{genre}
	titles := b.browse(q)
	if !strings.EqualFold(genre, GenreAnime) {
		return titles
	}
	q.Filter.Genres, q.Filter.Anime = nil, true
	anime := b.browse(q)
	if len(titles) == 0 {
		return anime
	}
	titles = append(slices.Clone(titles), anime...)
	slices.SortStableFunc(titles, func(x, y core.Title) int {
		if q.Sort == core.SortReleased {
			return y.Released.Compare(x.Released)
		}
		return cmp.Compare(y.Popularity, x.Popularity)
	})
	return titles
}
