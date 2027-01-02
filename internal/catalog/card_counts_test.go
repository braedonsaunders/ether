package catalog

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/store"
)

// A list of series whose seasons and episodes take too long to count goes out without
// these numbers. The page reads no episode then, nobody keeps it, and the next opening
// has them.
func TestAListOfSeriesGoesOutWithoutItsLateCounts(t *testing.T) {
	c := newChunkTestCatalog(t)
	keepUnionPages(t, c)
	aired := c.now().Add(-240 * time.Hour).Truncate(time.Second)
	var titles []core.Title
	for show := range int64(cardCountsAtOnce + 20) {
		key := core.ShowKey(100 + show)
		titles = append(titles, core.Title{Key: key, Type: core.TypeShow, Title: fmt.Sprintf("Series %03d", show), Released: aired, ChildCount: 9, LeafCount: 90},
			core.Title{Key: core.SeasonKey(100+show, 1), Type: core.TypeSeason, ShowKey: key, ParentKey: key, Title: "Season 1", Season: 1, Released: aired})
		if show == 0 {
			continue // no episode: its date is not that of one
		}
		for e := range 3 {
			titles = append(titles, core.Title{Key: core.EpisodeKey(100+show, 1, e+1), Type: core.TypeEpisode, ShowKey: key, ParentKey: core.SeasonKey(100+show, 1), Title: "Episode", Season: 1, Episode: e + 1,
				Released: aired.Add(time.Duration(e) * 200 * time.Hour)})
		}
	}
	if err := c.upsertMany(t.Context(), titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	q := core.BrowseQuery{Filter: core.Filter{Type: core.TypeShow}, Sort: core.SortTitle, Limit: 500}
	for name, read := range map[string]func(context.Context) (core.Page, error){
		"library": func(ctx context.Context) (core.Page, error) { return c.Browse(ctx, q) },
		"all libraries": func(ctx context.Context) (core.Page, error) {
			return c.BrowseCachedTitleUnion(ctx, core.BrowseQuery{Sort: q.Sort, Limit: q.Limit}, []core.Filter{q.Filter})
		},
	} {
		t.Run(name, func(t *testing.T) {
			c.showEpisodes = newShowEpisodesCache()
			c.cacheMu.Lock()
			c.browseCache.Clear()
			c.cacheMu.Unlock()
			c.ClearTitleSnapshots()
			limited, cancel := context.WithTimeout(core.WithBoundedItemTotals(t.Context()), time.Hour)
			defer cancel()
			ctx, stats := store.WithQueryStats(core.WithCardCounts(limited, 0))
			ctx, kept := responseexpiry.Track(ctx, nil)
			page, err := read(ctx)
			if err != nil || len(page.Items) != cardCountsAtOnce+20 || page.Total != len(page.Items) {
				t.Fatalf("%d series of %d, %v", len(page.Items), page.Total, err)
			}
			for _, title := range page.Items {
				if released := title.Key != core.ShowKey(100); title.AddedAt.IsZero() || released && !title.AddedAt.Equal(aired.Add(200*time.Hour)) {
					t.Fatalf("%s goes out with the date %v, want that of its latest episode", title.Title, title.AddedAt)
				}
				if !title.CountsLate || title.ChildCount != 0 || title.LeafCount != 0 {
					t.Fatalf("%s goes out with %d seasons and %d episodes, late %t", title.Title, title.ChildCount, title.LeafCount, title.CountsLate)
				}
			}
			if !kept.Until().Equal(responseexpiry.Never) {
				t.Error("the page without the numbers can be kept")
			}
			for _, s := range stats.Statements() {
				if strings.Contains(s.SQL, "GROUP BY e.show_key") || strings.Contains(s.SQL, "WITH seasons") {
					t.Errorf("the page reads episodes: %.200s", s.SQL)
				}
			}
			if idle := c.BackgroundIdle(); idle != nil {
				<-idle
			}
			next, stats := store.WithQueryStats(core.WithCardCounts(limited, time.Hour))
			again, err := read(next)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range stats.Statements() {
				if strings.Contains(s.SQL, "WITH seasons") {
					t.Error("the next opening counts again")
				}
			}
			c.showEpisodes = newShowEpisodesCache()
			c.cacheMu.Lock()
			c.browseCache.Clear()
			c.cacheMu.Unlock()
			c.ClearTitleSnapshots()
			want, err := read(limited)
			if err != nil || !reflect.DeepEqual(again, want) {
				t.Fatalf("the next opening is not the whole list (%v)\n%+v\nwant\n%+v", err, again.Items[1], want.Items[1])
			}
			if last := want.Items[1]; last.ChildCount != 1 || last.LeafCount != 2 {
				t.Errorf("%d seasons and %d episodes, want 1 and 2", last.ChildCount, last.LeafCount)
			}
			if !slices.EqualFunc(page.Items, want.Items, func(a, b core.Title) bool { return a.Key == b.Key }) {
				t.Error("another order without the numbers")
			}
		})
	}
}

// A database that is still being updated can't keep the counts yet. They aren't read
// again and again behind the pages then, only to be thrown away.
func TestCountsThatNobodyKeepsAreNotRead(t *testing.T) {
	c := newChunkTestCatalog(t)
	key := core.ShowKey(100)
	if err := c.UpsertTitle(t.Context(), core.Title{Key: key, Type: core.TypeShow, Title: "Series", Released: c.now().Add(-time.Hour)}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(t.Context(), `DROP TABLE `+showVersionTable); err != nil {
		t.Skip(err)
	}
	ctx, stats := store.WithQueryStats(t.Context())
	c.countBehind(ctx, []core.RatingKey{key})
	if idle := c.BackgroundIdle(); idle != nil {
		<-idle
	}
	for _, s := range stats.Statements() {
		if strings.Contains(s.SQL, "WITH seasons") {
			t.Error("the seasons are read for nothing")
		}
	}
	if c.lateCounts.running || len(c.lateCounts.shows) != 0 {
		t.Errorf("%d series are still to be counted", len(c.lateCounts.shows))
	}
}

// Where only some series are late, the others have their numbers and dates.
func TestCountsReadInTimeStay(t *testing.T) {
	c := newChunkTestCatalog(t)
	aired := c.now().Add(-240 * time.Hour).Truncate(time.Second)
	var items []core.Title
	for show := range int64(3) {
		key := core.ShowKey(100 + show)
		titles := []core.Title{{Key: key, Type: core.TypeShow, Title: "Series", Released: aired.Add(-time.Hour)}}
		items = append(items, titles[0])
		if show != 1 {
			titles = append(titles, core.Title{Key: core.EpisodeKey(100+show, 1, 1), Type: core.TypeEpisode, ShowKey: key, Title: "Episode", Season: 1, Episode: 1, Released: aired})
		}
		if err := c.upsertMany(t.Context(), titles, upsertOpts{detail: true, browsable: true}); err != nil {
			t.Fatal(err)
		}
	}
	want := slices.Clone(items)
	if err := c.hydrateTitleFacts(t.Context(), want, factsFull); err != nil {
		t.Fatal(err)
	}
	items[2].CountsLate = true
	if err := c.hydrateMetadataFacts(t.Context(), items, factsFull|factAirAdded); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if !items[i].AddedAt.Equal(want[i].AddedAt) {
			t.Errorf("series %d is dated %v, want %v", i, items[i].AddedAt, want[i].AddedAt)
		}
	}
	c.rememberTitles(c.writeGen.Load(), c.minuteBucket(), items)
	if _, ok := c.titleCache[items[2].Key]; ok || len(c.titleCache) < 2 {
		t.Errorf("a series without its numbers is kept (%t), %d titles are", ok, len(c.titleCache))
	}
}
