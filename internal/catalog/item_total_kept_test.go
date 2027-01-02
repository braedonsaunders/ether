package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// uncountedLists are lists that have no maintained total.
func uncountedLists() map[string]core.Filter {
	share := core.Filter{ExcludeContentRatings: []string{"NC-17", "R"}}
	with := func(set func(*core.Filter)) core.Filter {
		f := share
		set(&f)
		return f
	}
	return map[string]core.Filter{
		"ratings":      share,
		"named":        {ContentRatings: []string{"PG", "G", ""}},
		"label away":   {ExcludeCollectionNames: []string{"Named"}},
		"label":        {IncludeCollectionNames: []string{"half"}},
		"genre":        with(func(f *core.Filter) { f.Genres = []string{"Drama"} }),
		"genre away":   {ExcludeGenres: []string{"War"}, ExcludeContentRatings: []string{"R"}},
		"studios, cap": {MaxContentRating: "PG", ExcludeGenres: []string{"War"}, Studios: []string{"Studio 0", "Studio 1", "Studio 2"}},
		"years":        with(func(f *core.Filter) { f.YearFrom, f.YearTo = 1980, 2010 }),
	}
}

func manyTitles(t *testing.T, c *Catalog, first, films, series int) {
	t.Helper()
	var titles []core.Title
	for i := range films + series {
		title := core.Title{Key: core.MovieKey(int64(first + i)), Type: core.TypeMovie, Title: fmt.Sprintf("Title %05d", i*7919%(films+series)), Year: 1970 + i%50,
			Released: c.now().Add(-time.Duration(i%500+1) * time.Hour), ContentRating: []string{"PG", "G", "R", "", "TV-14", "PG"}[i%6],
			Genres: []string{[]string{"Drama", "War", "Drama"}[i%3]}, Studios: []string{fmt.Sprint("Studio ", i%4)}}
		if i >= films {
			title.Key, title.Type = core.ShowKey(int64(first+i)), core.TypeShow
		}
		titles = append(titles, title)
	}
	for chunk := range slices.Chunk(titles, 500) {
		if err := c.upsertMany(t.Context(), chunk, upsertOpts{detail: true, browsable: true}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.db.ExecContext(t.Context(), `INSERT INTO catalog_owner_tags(key,tag) SELECT key,'half' FROM catalog_titles WHERE key%8<>0 AND key>=? ON CONFLICT DO NOTHING`, core.MovieKey(int64(first))); err != nil {
		t.Fatal(err)
	}
}

// The first page of a list tells how many titles the list has. An app that
// believes a total that stops at 1,025 never asks for the rest.
func TestListsTellTheirExactTotalAtOnce(t *testing.T) {
	c := newChunkTestCatalog(t)
	keepUnionPages(t, c)
	manyTitles(t, c, 100, 4320, 4320)
	ctx := core.WithBoundedItemTotals(core.WithCatalogViewer(t.Context(), &core.User{ID: 9}))
	for name, f := range uncountedLists() {
		for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
			f.Type = typ
			for kind, read := range map[string]func(q core.BrowseQuery) (core.Page, error){
				"library":       func(q core.BrowseQuery) (core.Page, error) { q.Filter = f; return c.Browse(ctx, q) },
				"all libraries": func(q core.BrowseQuery) (core.Page, error) { return c.BrowseCachedTitleUnion(ctx, q, []core.Filter{f}) },
				"not kept": func(q core.BrowseQuery) (core.Page, error) {
					q.DirectTitleUnion = true
					return c.BrowseTitleUnion(ctx, q, []core.Filter{f})
				},
			} {
				first, err := read(core.BrowseQuery{Sort: core.SortTitle, Limit: 50})
				if err != nil {
					t.Fatal(name, kind, err)
				}
				seen := map[core.RatingKey]bool{}
				for offset := 0; ; offset += 400 {
					page, err := read(core.BrowseQuery{Sort: core.SortTitle, Offset: offset, Limit: 400})
					if err != nil {
						t.Fatal(name, kind, err)
					}
					if page.Total != first.Total {
						t.Fatalf("%s, %s %s: %d titles on the first page, %d from %d on", name, kind, typ, first.Total, page.Total, offset)
					}
					for _, title := range page.Items {
						seen[title.Key] = true
					}
					if len(page.Items) == 0 {
						break
					}
				}
				if first.Total != len(seen) || !first.TotalExact || len(seen) <= itemTotalCap {
					t.Errorf("%s, %s %s: the first page tells %d titles (exact %t), all pages have %d", name, kind, typ, first.Total, first.TotalExact, len(seen))
				}
			}
		}
	}
}

// A slow disk doesn't get through a thousand titles while a page waits. The list then
// has its number from the count that isn't tied to the page, a short list, too.
func TestACountUpToTheCapTakesNoPage(t *testing.T) {
	defer func(patience time.Duration) { cappedCountPatience = patience }(cappedCountPatience)
	c, lists, _ := movingLists(t)
	ctx := core.WithBoundedItemTotals(core.WithCatalogViewer(t.Context(), &core.User{ID: 9}))
	few := core.Filter{Type: core.TypeMovie, ExcludeContentRatings: []string{"R"}, YearFrom: 1970, YearTo: 1971}
	lists["short, library"] = func(ctx context.Context, q core.BrowseQuery) (core.Page, error) {
		q.Filter = few
		return c.Browse(ctx, q)
	}
	lists["short, all libraries"] = func(ctx context.Context, q core.BrowseQuery) (core.Page, error) {
		return c.BrowseCachedTitleUnion(ctx, q, []core.Filter{few})
	}
	want := map[string]int{}
	for name, read := range lists {
		page, err := read(ctx, core.BrowseQuery{Sort: core.SortTitle, Limit: 50})
		if err != nil {
			t.Fatal(name, err)
		}
		want[name] = page.Total
		if short := strings.HasPrefix(name, "short"); short != (page.Total <= itemTotalCap) || len(page.Items) != 50 {
			t.Fatalf("%s: %d titles, %d on the page", name, page.Total, len(page.Items))
		}
	}
	cappedCountPatience = 0
	c.itemTotals.Forget()
	for name, read := range lists {
		if page, err := read(ctx, core.BrowseQuery{Sort: core.SortTitle, Limit: 50}); err != nil || page.Total != want[name] || len(page.Items) != 50 {
			t.Errorf("%s: %d titles (%d on the page), want %d, %v", name, page.Total, len(page.Items), want[name], err)
		}
	}
}

// What a viewer hasn't watched is the library less the few that they have. Counted
// title by title it takes so long on a large library that the first page went out with
// the number of all films and series together.
func TestUnwatchedTitlesAreCountedFromTheWatchedOnes(t *testing.T) {
	c := newChunkTestCatalog(t)
	keepUnionPages(t, c)
	manyTitles(t, c, 100, 1500, 1400)
	const watched = 7
	for i := range watched {
		for _, key := range []core.RatingKey{core.MovieKey(int64(100 + i)), core.ShowKey(int64(1600 + i))} {
			if _, err := c.db.ExecContext(t.Context(), `INSERT INTO state_watch(user_id,rating_key,view_count,last_viewed_at) VALUES(1,?,1,1)`, key); err != nil {
				t.Fatal(err)
			}
		}
	}
	yes := true
	owner := core.WithFirstPageItemTotal(core.WithBoundedItemTotals(core.WithCatalogViewer(t.Context(), &core.User{ID: 1, IsOwner: true})))
	for typ, all := range map[core.MediaType]int{core.TypeMovie: 1500, core.TypeShow: 1400} {
		f := core.Filter{Type: typ, Group: &core.FilterGroup{UserID: 1, Unwatched: &yes}}
		for name, read := range map[string]func(context.Context, core.BrowseQuery) (core.Page, error){
			"library": func(ctx context.Context, q core.BrowseQuery) (core.Page, error) {
				q.Filter = f
				return c.Browse(ctx, q)
			},
			"all libraries": func(ctx context.Context, q core.BrowseQuery) (core.Page, error) {
				return c.BrowseCachedTitleUnion(ctx, q, []core.Filter{f})
			},
		} {
			q := core.BrowseQuery{Sort: core.SortTitle, Limit: 50}
			// Before anybody has counted it the page tells how many there are at most.
			c.itemTotals.Patience = time.Nanosecond
			c.itemTotals.Forget()
			free := holdCounts(t, c, name+string(typ))
			if page, err := read(owner, q); err != nil || page.Total < all-watched || page.Total > all {
				t.Errorf("%s of %s: %d at first, want no more than the %d there are, %v", typ, name, page.Total, all, err)
			}
			free()
			c.itemTotals.Patience = time.Hour
			if _, err := read(owner, q); err != nil { // the count behind that page ends
				t.Fatal(err)
			}
			c.itemTotals.Forget()
			c.cacheMu.Lock()
			c.browseCache.Clear()
			if c.titleUnionRanks != nil {
				c.titleUnionRanks.Clear()
			}
			c.cacheMu.Unlock()
			measured, stats := store.WithQueryStats(owner)
			page, err := read(measured, q)
			if err != nil || page.Total != all-watched {
				t.Errorf("%s of %s: %d unwatched, want %d, %v", typ, name, page.Total, all-watched, err)
			}
			quick := false
			for _, stmt := range stats.Statements() {
				quick = quick || strings.HasPrefix(stmt.SQL, "SELECT COUNT(*) FROM catalog_titles t WHERE t.key IN (")
			}
			if !quick {
				t.Errorf("%s of %s: every title was looked at", typ, name)
			}
		}
	}
}

// All films of the server, with files of one's own among them: a film that is in both
// libraries counts once.
func TestAllFilmsWithOwnFilesTellTheirExactTotalAtOnce(t *testing.T) {
	c := newChunkTestCatalog(t)
	keepUnionPages(t, c)
	manyTitles(t, c, 100, 1500, 0)
	manyTitles(t, c, 9000, 300, 0)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := c.db.ExecContext(t.Context(), q, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Of the films with a file 200 are nowhere else, 40 are in the other library as well.
	exec(`UPDATE catalog_titles SET browsable=0 WHERE key>=? AND key<?`, core.MovieKey(9000), core.MovieKey(9300))
	own := core.LocalCatalogueSource(7)
	exec(`INSERT INTO libraries_catalogue_members(source_id,key)
		SELECT ?,key FROM catalog_titles WHERE key>=? AND key<? OR key>=? AND key<?`,
		own, core.MovieKey(9000), core.MovieKey(9200), core.MovieKey(100), core.MovieKey(140))
	c.CatalogueSourcesChanged()
	filters := []core.Filter{{Type: core.TypeMovie}, {Type: core.TypeMovie, CatalogueSources: []string{own}}}
	for name, rules := range map[string]core.Filter{"no limits": {}, "limits": {ExcludeContentRatings: []string{"NC-17"}}} {
		ctx := core.WithBoundedItemTotals(core.WithCatalogViewer(t.Context(), &core.User{ID: 9}))
		for i := range filters {
			filters[i].ExcludeContentRatings = rules.ExcludeContentRatings
		}
		seen := map[core.RatingKey]bool{}
		for offset := 0; offset <= 1700; offset += 100 {
			page, err := c.BrowseCachedTitleUnion(ctx, core.BrowseQuery{Sort: core.SortTitle, Offset: offset, Limit: 100}, filters)
			if err != nil {
				t.Fatal(name, err)
			}
			if page.Total != 1700 {
				t.Fatalf("%s: %d films from %d on, want 1700", name, page.Total, offset)
			}
			for _, title := range page.Items {
				seen[title.Key] = true
			}
		}
		if len(seen) != 1700 {
			t.Errorf("%s: %d films on all pages, want 1700", name, len(seen))
		}
	}
}

// The log names a list in words, without what its rules ask for or keep away.
func TestTheLogNamesAKindOfList(t *testing.T) {
	for want, filters := range map[string][]core.Filter{
		"movies, rules: 0": {{Type: core.TypeMovie, GateNow: 5}},
		"shows, rules: 2":  {{Type: core.TypeShow, Genres: []string{"Secret"}, YearFrom: 1990}},
		"movies and shows, rules: 1, libraries joined: 2, with limits": {{Type: core.TypeMovie, Studios: []string{"Secret"}}, {Type: core.TypeShow, ExcludeCollectionNames: []string{"Secret"}}},
	} {
		if got := listName(filters...); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}

// The same for episodes and seasons, for all, by a rule, by what was watched and of
// one studio.
func TestEpisodeListsTellTheirExactTotalAtOnce(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := core.WithBoundedItemTotals(core.WithCatalogViewer(t.Context(), &core.User{ID: 9}))
	aired := c.now().Add(-240 * time.Hour)
	var titles []core.Title
	for show := range int64(12) {
		parent := core.Title{Key: core.ShowKey(100 + show), Type: core.TypeShow, Title: fmt.Sprint("Series ", show), Released: aired, Studios: []string{"One"}, ContentRating: []string{"TV-PG", "TV-PG", "TV-MA"}[show%3]}
		titles = append(titles, parent)
		for n := range 150 {
			season := core.Title{Key: core.SeasonKey(100+show, n+1), Type: core.TypeSeason, ShowKey: parent.Key, ParentKey: parent.Key, Title: fmt.Sprint("Season ", n+1), Season: n + 1, Released: aired}
			titles = append(titles, season)
			for e := range 2 {
				titles = append(titles, core.Title{Key: core.EpisodeKey(100+show, n+1, e+1), Type: core.TypeEpisode, ShowKey: parent.Key, ParentKey: season.Key,
					Title: fmt.Sprintf("Episode %d-%d-%d", show, n, e), Season: n + 1, Episode: e + 1, Released: aired})
			}
		}
	}
	for chunk := range slices.Chunk(titles, 500) {
		if err := c.upsertMany(t.Context(), chunk, upsertOpts{detail: true, browsable: true}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.db.ExecContext(t.Context(), `INSERT INTO state_watch(user_id,rating_key,view_count,last_viewed_at)
		SELECT 9,key,1,5000 FROM catalog_titles WHERE type='episode' AND key%2=0`); err != nil {
		t.Fatal(err)
	}
	marks := func(watched bool) *core.FilterGroup {
		g := &core.FilterGroup{UserID: 9}
		if watched {
			g.Watched = &watched
		} else {
			unwatched := true
			g.Unwatched = &unwatched
		}
		return g
	}
	for _, list := range []struct {
		name   string
		filter core.Filter
		read   func(context.Context, core.BrowseQuery) (core.Page, error)
		sort   core.SortOrder
		total  int
	}{
		{"episodes", core.Filter{Type: core.TypeEpisode}, c.BrowseStoredEpisodes, core.SortTitle, 3600},
		{"episodes by a rule", core.Filter{Type: core.TypeEpisode, MaxContentRating: "TV-PG"}, c.BrowseStoredEpisodes, "", 2400},
		{"watched", core.Filter{Type: core.TypeEpisode, Group: marks(true)}, c.BrowseStoredEpisodes, "", 1800},
		{"unwatched", core.Filter{Type: core.TypeEpisode, Group: marks(false)}, c.BrowseStoredEpisodes, "", 1800},
		{"a studio by date", core.Filter{Type: core.TypeEpisode, Studios: []string{"One"}}, c.BrowseStoredEpisodes, core.SortReleased, 3600},
		{"seasons", core.Filter{Type: core.TypeSeason}, c.BrowseStoredSeasons, "", 1800},
		{"seasons by a rule", core.Filter{Type: core.TypeSeason, MaxContentRating: "TV-PG"}, c.BrowseStoredSeasons, "", 1200},
	} {
		seen := map[core.RatingKey]bool{}
		for offset := 0; offset == 0 || offset < list.total+400; offset += 400 {
			page, err := list.read(ctx, core.BrowseQuery{Filter: list.filter, Sort: list.sort, Offset: offset, Limit: 400})
			if err != nil {
				t.Fatal(list.name, err)
			}
			if page.Total != list.total {
				t.Errorf("%s: %d titles from %d on, want %d", list.name, page.Total, offset, list.total)
				break
			}
			for _, title := range page.Items {
				seen[title.Key] = true
			}
		}
		if len(seen) != list.total && !t.Failed() {
			t.Errorf("%s: %d titles on all pages, want %d", list.name, len(seen), list.total)
		}
	}
	if total, err := c.CountPlayedEpisodes(ctx, core.Filter{Type: core.TypeEpisode}, 9, 0); err != nil || total != 1800 {
		t.Errorf("%d watched episodes (%v), want 1800", total, err)
	}
}

// While titles come in, a list gives the total it has and counts again behind the
// page. The last page still tells the true end.
func TestAKeptTotalServesWhileTheLibraryChanges(t *testing.T) {
	c := newChunkTestCatalog(t)
	c.itemTotals.Rest = time.Hour
	manyTitles(t, c, 100, 3600, 0)
	ctx := core.WithBoundedItemTotals(t.Context())
	q := core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie, ExcludeContentRatings: []string{"R"}}, Sort: core.SortTitle, Limit: 50}
	first, err := c.Browse(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	add := core.Title{Key: core.MovieKey(90_001), Type: core.TypeMovie, Title: "Zz last", Released: c.now().Add(-time.Hour), ContentRating: "PG"}
	if err := c.upsertMany(ctx, []core.Title{add}, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	counts := func(q core.BrowseQuery) (core.Page, bool) {
		t.Helper()
		measured, stats := store.WithQueryStats(ctx)
		page, err := c.Browse(measured, q)
		if err != nil {
			t.Fatal(err)
		}
		for _, stmt := range stats.Statements() {
			if len(stmt.SQL) > 20 && stmt.SQL[:20] == "SELECT COUNT(*) FROM" && stmt.SQL[len(stmt.SQL)-15:] != "LIMIT ?) matches"[1:] {
				return page, true
			}
		}
		return page, false
	}
	page, counted := counts(q)
	if page.Total != first.Total || counted {
		t.Fatalf("%d titles, counted before the page %t; want the kept %d at once", page.Total, counted, first.Total)
	}
	q.Offset = first.Total - 10
	page, _ = counts(q)
	if len(page.Items) != 11 || page.Items[10].Key != add.Key || page.Total != first.Total+1 {
		t.Fatalf("the last page has %d titles and tells %d, want 11 and %d", len(page.Items), page.Total, first.Total+1)
	}
	// The next count, behind a page, finds it.
	c.itemTotals.Rest = -1 // none
	for q.Offset = 0; !page.TotalExact || page.Total != first.Total+1; {
		page, _ = counts(q)
		if page.Total != first.Total && page.Total != first.Total+1 {
			t.Fatalf("%d titles, want %d or %d", page.Total, first.Total, first.Total+1)
		}
	}
	// Other rules never get this total.
	q.Filter.ExcludeContentRatings = []string{"R", "G"}
	if page, _ = counts(q); page.Total >= first.Total || !page.TotalExact {
		t.Fatalf("%d titles (exact %t) for stricter rules, want fewer than %d", page.Total, page.TotalExact, first.Total)
	}
}

// movingLists are lists by rules that move on with the clock, with what is available,
// and with what another server holds and plays. later moves the clock.
func movingLists(t *testing.T) (c *Catalog, lists map[string]func(context.Context, core.BrowseQuery) (core.Page, error), later func(time.Duration)) {
	t.Helper()
	c = newChunkTestCatalog(t)
	keepUnionPages(t, c)
	manyTitles(t, c, 100, 2400, 0)
	c.itemTotals.Rest = time.Hour
	at := c.now().Truncate(time.Minute).Add(58 * time.Second)
	c.SetNow(func() time.Time { return at })
	aired := at.Add(-240 * time.Hour)
	var episodes []core.Title
	for show := range int64(8) {
		parent := core.Title{Key: core.ShowKey(9000 + show), Type: core.TypeShow, Title: fmt.Sprint("Series ", show), Released: aired, Studios: []string{"One"}}
		if show >= 6 {
			parent.Studios, parent.ContentRating = []string{"Two"}, "R"
		}
		episodes = append(episodes, parent)
		for n := range 300 {
			season := core.Title{Key: core.SeasonKey(9000+show, n+1), Type: core.TypeSeason, ShowKey: parent.Key, ParentKey: parent.Key, Title: fmt.Sprint("Season ", n+1), Season: n + 1, Released: aired}
			episodes = append(episodes, season, core.Title{Key: core.EpisodeKey(9000+show, n+1, 1), Type: core.TypeEpisode, ShowKey: parent.Key, ParentKey: season.Key,
				Title: fmt.Sprintf("Episode %d-%d", show, n), Season: n + 1, Episode: 1, Released: aired})
		}
	}
	for chunk := range slices.Chunk(episodes, 500) {
		if err := c.upsertMany(t.Context(), chunk, upsertOpts{detail: true, browsable: true}); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS availability_gate(policy TEXT NOT NULL, rating_key BIGINT NOT NULL, closed BIGINT NOT NULL, PRIMARY KEY(policy,rating_key))`,
		`CREATE TABLE IF NOT EXISTS media_server_hidden(protocol TEXT NOT NULL, key BIGINT NOT NULL, PRIMARY KEY(protocol,key))`,
		`INSERT INTO availability_gate(policy,rating_key,closed) SELECT 'digital',key,0 FROM catalog_titles`,
	} {
		if _, err := c.db.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	rev := uint64(0)
	gated := func(f core.Filter) core.Filter {
		rev++ // each look at what is available
		f.GatePolicy, f.GateNow, f.GateRev, f.SharedGateRevision = "digital", at.Unix(), rev, fmt.Sprint(rev)
		f.StepAsideProtocol, f.StepAsideRevision, f.StepAsideSessionKeys = "plex", rev, []core.RatingKey{core.MovieKey(int64(100 + rev))}
		f.MovieGateCutoff = MovieEvidenceCutoff(at, 90)
		f.ShowGateCutoff = at.Add(-90 * 24 * time.Hour).Unix()
		return f
	}
	films := core.Filter{Type: core.TypeMovie, ExcludeContentRatings: []string{"R"}}
	return c, map[string]func(context.Context, core.BrowseQuery) (core.Page, error){
		"library": func(ctx context.Context, q core.BrowseQuery) (core.Page, error) {
			q.Filter = gated(films)
			return c.Browse(ctx, q)
		},
		"all libraries": func(ctx context.Context, q core.BrowseQuery) (core.Page, error) {
			return c.BrowseCachedTitleUnion(ctx, q, []core.Filter{gated(films)})
		},
		"not kept": func(ctx context.Context, q core.BrowseQuery) (core.Page, error) {
			q.DirectTitleUnion = true
			return c.BrowseTitleUnion(ctx, q, []core.Filter{gated(films)})
		},
		"episodes": func(ctx context.Context, q core.BrowseQuery) (core.Page, error) {
			q.Filter = gated(core.Filter{Type: core.TypeEpisode, ExcludeContentRatings: []string{"R"}})
			return c.BrowseStoredEpisodes(ctx, q)
		},
		"seasons": func(ctx context.Context, q core.BrowseQuery) (core.Page, error) {
			q.Filter = gated(core.Filter{Type: core.TypeSeason, ExcludeContentRatings: []string{"R"}})
			return c.BrowseStoredSeasons(ctx, q)
		},
		"a studio's episodes": func(ctx context.Context, q core.BrowseQuery) (core.Page, error) {
			q.Filter, q.Sort = gated(core.Filter{Type: core.TypeEpisode, Studios: []string{"One"}}), core.SortReleased
			return c.BrowseStoredEpisodes(ctx, q)
		},
	}, func(d time.Duration) { at = at.Add(d) }
}

// A list is still the same one two minutes later: its second page says what the first
// one said.
func TestTheSecondPageKnowsTheNumberLater(t *testing.T) {
	c, lists, later := movingLists(t)
	ctx := core.WithBoundedItemTotals(core.WithCatalogViewer(t.Context(), &core.User{ID: 9}))
	for name, read := range lists {
		first, err := read(ctx, core.BrowseQuery{Sort: core.SortTitle, Limit: 50})
		if err != nil || first.Total <= itemTotalCap {
			t.Fatalf("%s: %d titles, %v", name, first.Total, err)
		}
		// With this patience a page that doesn't know the number says 1,025.
		c.itemTotals.Patience = time.Nanosecond
		later(2 * time.Minute)
		second, err := read(ctx, core.BrowseQuery{Sort: core.SortTitle, Offset: 50, Limit: 50})
		if err != nil || second.Total != first.Total {
			t.Errorf("%s: %d titles on the first page, %d on the second, %v", name, first.Total, second.Total, err)
		}
		c.itemTotals.Patience = time.Hour
	}
}

// A count can take long. The owner's first page waits for it, and when that takes too long
// it tells how many titles there are at most, so that Infuse leaves none out. The next
// one tells the list's own number.
func TestTheOwnersFirstPageOfASlowCount(t *testing.T) {
	for name, takes := range map[string]time.Duration{"waits": 5 * time.Second, "too long": time.Minute} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, lists, _ := movingLists(t)
				c.itemTotals.Patience = 0 // as in the app
				delete(lists, "not kept") // the same titles as all libraries, so the same number
				owner := core.WithFirstPageItemTotal(core.WithBoundedItemTotals(core.WithCatalogViewer(t.Context(), &core.User{ID: 1, IsOwner: true})))
				q := core.BrowseQuery{Sort: core.SortTitle, Limit: 50}
				for list, read := range lists {
					free := holdCounts(t, c, list)
					ctx, cancel := context.WithTimeout(owner, 15*time.Second)
					time.AfterFunc(takes, free)
					begun := time.Now()
					first, err := read(ctx, q)
					waited := time.Since(begun)
					cancel()
					want, wait := first.Total < 2400, takes
					if takes > 10*time.Second {
						want, wait = first.Total >= 2400, 10*time.Second
					}
					if err != nil || !want || first.Total <= itemTotalCap || len(first.Items) != 50 || waited != wait {
						t.Errorf("%s: %d titles (%d on the page) after %v, %v", list, first.Total, len(first.Items), waited, err)
					}
					time.Sleep(takes)
					synctest.Wait()
					next, err := read(owner, q)
					if err != nil || next.Total <= itemTotalCap || next.Total >= 2400 || takes < 10*time.Second && next.Total != first.Total {
						t.Errorf("%s: %d titles at first, %d the next time, %v", list, first.Total, next.Total, err)
					}
				}
			})
		})
	}
}

// holdCounts takes all places for counts until free is called.
func holdCounts(t *testing.T, c *Catalog, name string) (free func()) {
	t.Helper()
	release := make(chan struct{})
	for i := range 4 {
		_, _, ok := c.itemTotals.Exact(t.Context(), fmt.Sprint("held for ", name, i), "", true, func(context.Context) (int, error) {
			<-release
			return 0, nil
		})
		if ok {
			t.Fatal("a number from a count that is held")
		}
	}
	return sync.OnceFunc(func() { close(release) })
}

// Infuse believes the first page. The owner's lists tell their own number there, also
// when the clock or a new title has moved on since they were counted, and never that of
// the whole library.
func TestTheOwnersFirstPageKeepsTheNumber(t *testing.T) {
	c, lists, later := movingLists(t)
	ctx := core.WithFirstPageItemTotal(core.WithBoundedItemTotals(core.WithCatalogViewer(t.Context(), &core.User{ID: 1, IsOwner: true})))
	kinds, err := c.tallyKinds(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for name, read := range lists {
		q := core.BrowseQuery{Sort: core.SortTitle, Limit: 50}
		first, err := read(ctx, q)
		if err != nil || first.Total <= itemTotalCap {
			t.Fatalf("%s: %d titles, %v", name, first.Total, err)
		}
		later(2 * time.Minute)
		if page, err := read(ctx, q); err != nil || page.Total != first.Total {
			t.Errorf("%s: %d titles at first, %d two minutes later (all: %v), %v", name, first.Total, page.Total, kinds, err)
		}
		add := core.Title{Key: core.MovieKey(80_000 + int64(len(name))), Type: core.TypeMovie, Title: "New", Released: c.now().Add(-time.Hour), ContentRating: "R"}
		if err := c.upsertMany(ctx, []core.Title{add}, upsertOpts{detail: true, browsable: true}); err != nil {
			t.Fatal(err)
		}
		if page, err := read(ctx, q); err != nil || page.Total != first.Total {
			t.Errorf("%s: %d titles at first, %d after a new title (all: %v), %v", name, first.Total, page.Total, kinds, err)
		}
	}
}
