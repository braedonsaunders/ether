package catalog

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Whether an episode has a keyword, genre or tag of its own is asked of the
// series of the page only. A library whose every episode has a genre must not be
// read for one series.
func TestEpisodeVarietiesReadOnlyTheirShows(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	released := c.now().AddDate(0, 0, -30)
	add := func(first, last int64, genre bool) {
		t.Helper()
		var titles []core.Title
		for id := first; id <= last; id++ {
			titles = append(titles, core.Title{Key: core.ShowKey(id), Type: core.TypeShow, Title: fmt.Sprint("Series ", id), Released: released, ContentRating: "TV-PG"})
			for n := 1; n <= 10; n++ {
				e := core.Title{Key: core.EpisodeKey(id, 1, n), Type: core.TypeEpisode, ShowKey: core.ShowKey(id), Season: 1, Episode: n, Title: "Episode", Released: released, ContentRating: "TV-PG"}
				if genre {
					e.Genres = []string{"Drama", "War"}
				}
				titles = append(titles, e)
			}
		}
		if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
			t.Fatal(err)
		}
	}
	add(1, 2, false)
	// A copy of the show's genres says nothing.
	for _, key := range []core.RatingKey{core.ShowKey(1), core.EpisodeKey(1, 1, 1), core.EpisodeKey(1, 1, 2)} {
		if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_genres(key,genre) VALUES(?,'Comedy')`, key); err != nil {
			t.Fatal(err)
		}
	}
	add(3, 4, true)
	// An episode with a key that was given out, not made from its show's.
	given, _ := core.AllocatedKey(core.KindEpisode, 1)
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title,show_key,season,episode,browsable,adult,released_ts) VALUES(?,'episode',0,'Given','given',?,1,99,1,0,?)`,
		given, core.ShowKey(2), released.Unix()); err != nil {
		t.Fatal(err)
	}
	asked := []core.RatingKey{core.ShowKey(1), core.ShowKey(2), core.ShowKey(3), core.ShowKey(9)}
	tellable := 3 // the fourth isn't there
	check := func(want ...core.RatingKey) int64 {
		t.Helper()
		store.CaptureStatementArgs(true)
		defer store.CaptureStatementArgs(false)
		measured, stats := store.WithQueryStats(ctx)
		told, err := c.EpisodeVarieties(measured, asked, true)
		if err != nil {
			t.Fatal(err)
		}
		for show, kinds := range told {
			if kinds.OwnKeywords || kinds.OwnGenres == slices.Contains(want, show) {
				t.Fatalf("series %d: own genres %t, own keywords %t; want genres for all but %v", show, kinds.OwnGenres, kinds.OwnKeywords, want)
			}
		}
		if len(told) != tellable {
			t.Fatalf("told %v, want %d series", told, tellable)
		}
		var steps int64
		if store.DialectOf(c.db) == store.SQLite {
			for _, stmt := range stats.Statements() {
				if !strings.Contains(stmt.SQL, "catalog_show_episode_ratings") {
					continue
				}
				n, err := store.SQLiteStatementSteps(ctx, c.db, stmt.SQL, stmt.Args[0])
				if err != nil {
					t.Fatal(err)
				}
				steps += n
			}
		}
		return steps
	}
	few := check(core.ShowKey(1), core.ShowKey(2))
	add(10, 200, true)
	if many := check(core.ShowKey(1), core.ShowKey(2)); store.DialectOf(c.db) == store.SQLite && (few == 0 || many > few+few/5) {
		t.Errorf("%d steps in a library of 4 series, %d in one of 195", few, many)
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_genres(key,genre) VALUES(?,'War')`, given); err != nil {
		t.Fatal(err)
	}
	check(core.ShowKey(1))
	if _, err := c.db.ExecContext(ctx, `UPDATE catalog_titles SET season=2025 WHERE key=?`, core.EpisodeKey(1, 1, 1)); err != nil {
		t.Fatal(err)
	}
	// A viewer who blocks no genres isn't told of them.
	if told, err := c.EpisodeVarieties(ctx, asked, false); err != nil || told[core.ShowKey(3)].OwnGenres {
		t.Fatalf("own genres without being asked: %v %v", told, err)
	}
	tellable = 2
	check()
}
