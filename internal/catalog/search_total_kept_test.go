package catalog

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The next page of a search, and the same word again, take the total of the first. It is
// counted again once a title is written or something that a viewer's rules read has
// changed, and it is the counted one beside live titles from outside, too.
func TestTotalOfASearchIsKeptUntilSomethingChanges(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := core.WithSearchLocalOnly(t.Context())
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	film := func(id int) core.Title {
		return core.Title{Key: core.MovieKey(int64(id)), Type: core.TypeMovie, Title: fmt.Sprintf("The Pine %d", id), Released: now.AddDate(-1, 0, 0),
			ContentRating: []string{"PG", "R"}[id%2], CollectionID: int64(60 + id%2), CollectionName: []string{"Forest", "Desert"}[id%2]}
	}
	var titles []core.Title
	for id := range 40 {
		titles = append(titles, film(id+1))
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	live := []core.Title{film(3), film(4), {Key: core.MovieKey(9001), Type: core.TypeMovie, Title: "The Pine Elsewhere", Released: now.AddDate(-1, 0, 0)}}
	label := core.Filter{Type: core.TypeMovie, IncludeCollectionNames: []string{"Forest", "Owner's pick"}}
	noR := core.Filter{Type: core.TypeMovie, ExcludeContentRatings: []string{"R"}}
	read := func(f core.Filter, offset int, live []core.Title) (page core.CanonicalSearchPage, counted bool) {
		t.Helper()
		stats, seen := store.WithQueryStats(ctx)
		page, _, err := c.StoredRootSearchPage(stats, "the pine", []core.MediaType{core.TypeMovie}, []core.Filter{f}, core.SearchPageOrder{}, offset, 5, nil, slices.Clone(live), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, stmt := range seen.Statements() {
			counted = counted || strings.Contains(stmt.SQL, "THEN 1 END)>0 THEN 1 ELSE 0 END") && !strings.Contains(stmt.SQL, "FROM eligible r WHERE ")
		}
		return page, counted
	}
	expect := func(what string, f core.Filter, offset int, live []core.Title, want int, wantCounted bool) {
		t.Helper()
		page, counted := read(f, offset, live)
		if page.Total != want || counted != wantCounted {
			t.Errorf("%s: %d titles, counted %t, want %d, %t", what, page.Total, counted, want, wantCounted)
		}
	}
	for name, f := range map[string]core.Filter{"label": label, "no R": noR} {
		expect(name+", first page", f, 0, nil, 20, true)
		expect(name+", second page", f, 5, nil, 20, false)
		expect(name+", with live titles", f, 0, live[:2], 20+1, false)
		if fresh, _ := read(f, 0, live[:2]); fresh.Total != 21 {
			t.Errorf("%s: %d titles", name, fresh.Total)
		}
	}
	// The other viewer's total is another one.
	expect("nobody's label", core.Filter{Type: core.TypeMovie, IncludeCollectionNames: []string{"Sea"}}, 0, nil, 0, true)

	// An owner's tag lets another film in; the catalogue's own stamp doesn't move for it.
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_owner_tags(key,tag) VALUES(?,'owner''s pick')`, core.MovieKey(1)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `UPDATE viewer_policy_epoch SET generation=generation+1 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	expect("a new tag", label, 0, nil, 21, true)
	expect("a new tag, again", label, 5, nil, 21, false)
	if err := c.UpsertTitle(ctx, film(42), true); err != nil {
		t.Fatal(err)
	}
	expect("a new film", label, 0, nil, 22, true)
	now = now.Add(2 * time.Minute)
	expect("two minutes later", label, 0, nil, 22, true)
}

// Vela's search for series also counts those with an episode of that name. The same word
// and rules in another search have another total, whichever is asked first.
func TestKeptTotalIsThatOfTheSameLists(t *testing.T) {
	for _, first := range []bool{true, false} {
		c := newChunkTestCatalog(t)
		ctx := core.WithSearchLocalOnly(t.Context())
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		c.SetNow(func() time.Time { return now })
		aired := now.AddDate(-1, 0, 0)
		show := func(id int64, name string) core.Title {
			return core.Title{Key: core.ShowKey(id), Type: core.TypeShow, Title: name, Released: aired, LastAirDate: aired}
		}
		if err := c.upsertMany(ctx, []core.Title{show(1, "Harbour"), show(2, "Elsewhere"),
			{Key: core.EpisodeKey(2, 1, 1), Type: core.TypeEpisode, ShowKey: core.ShowKey(2), Season: 1, Episode: 1, Title: "Harbour", Released: aired}},
			upsertOpts{detail: true, browsable: true}); err != nil {
			t.Fatal(err)
		}
		for _, parents := range []bool{first, !first, first} {
			page, _, err := c.StoredRootSearchPage(ctx, "harbour", []core.MediaType{core.TypeShow}, []core.Filter{{Type: core.TypeShow}},
				core.SearchPageOrder{MatchEpisodeParents: parents}, 0, 5, nil, nil, nil, nil)
			want := 1
			if parents {
				want = 2
			}
			if err != nil || page.Total != want {
				t.Errorf("episodes' series %t, asked first %t: %d titles, %v, want %d", parents, first, page.Total, err, want)
			}
		}
	}
}

// The rules about a season name the second they are asked in. The total is the
// same one three seconds later.
func TestKeptTotalOfSeasonsOutlivesTheSecond(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("PostgreSQL looks at each season")
	}
	ctx := core.WithSearchLocalOnly(t.Context())
	now := time.Date(2026, 6, 1, 12, 0, 10, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	aired := now.AddDate(-1, 0, 0)
	if err := c.upsertMany(ctx, []core.Title{
		{Key: core.ShowKey(1), Type: core.TypeShow, Title: "Harbour", Released: aired, LastAirDate: aired},
		{Key: core.SeasonKey(1, 1), Type: core.TypeSeason, ShowKey: core.ShowKey(1), Season: 1, Title: "Harbour Season", Released: aired, ChildCount: 1},
		{Key: core.EpisodeKey(1, 1, 1), Type: core.TypeEpisode, ShowKey: core.ShowKey(1), Season: 1, Episode: 1, Title: "Harbour Lights", Released: aired},
	}, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	read := func() (total, counts int) {
		t.Helper()
		stats, seen := store.WithQueryStats(ctx)
		page, _, err := c.StoredRootSearchPage(stats, "harbour", []core.MediaType{core.TypeShow, core.TypeSeason, core.TypeEpisode},
			[]core.Filter{{Type: core.TypeShow}, {Type: core.TypeSeason}, {Type: core.TypeEpisode}}, core.SearchPageOrder{}, 0, 5, nil, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, stmt := range seen.Statements() {
			if strings.Contains(stmt.SQL, "series AS MATERIALIZED") {
				counts++
			}
		}
		return page.Total, counts
	}
	if total, counts := read(); total != 3 || counts == 0 {
		t.Fatalf("%d titles, counted %d times", total, counts)
	}
	now = now.Add(3 * time.Second)
	if total, counts := read(); total != 3 || counts != 0 {
		t.Fatalf("three seconds later: %d titles, counted %d times", total, counts)
	}
}
