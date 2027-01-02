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

// A search whose client shows no total gives the page, the name evidence and
// the "more follows" of one that counts, and counts nothing.
func TestStoredSearchWithoutTotalGivesTheSamePage(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	released := c.now().Add(-72 * time.Hour)
	titles := []core.Title{
		{Key: core.MovieKey(1), Title: "Star"},
		{Key: core.MovieKey(2), Title: "The Star"},
		{Key: core.MovieKey(3), Title: "Starlight", ContentRating: "R"},
		{Key: core.MovieKey(4), Title: "Lone Wolf", Cast: []core.Person{{Name: "Orla Quill", TMDB: 77}}},
		{Key: core.MovieKey(5), Title: "Star Later", Released: c.now().Add(24 * time.Hour)},
	}
	for i := range 40 {
		titles = append(titles, core.Title{Key: core.MovieKey(int64(100 + i)), Title: fmt.Sprintf("Lone Star %d", i), Popularity: float64(i % 7)},
			core.Title{Key: core.ShowKey(int64(100 + i)), Type: core.TypeShow, Title: fmt.Sprintf("Another Lone Night %d", i)})
	}
	for i := range titles {
		if titles[i].Type == "" {
			titles[i].Type = core.TypeMovie
		}
		if titles[i].Released.IsZero() {
			titles[i].Released = released
		}
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	types := []core.MediaType{core.TypeMovie, core.TypeShow}
	all := []core.Filter{{Type: core.TypeMovie}, {Type: core.TypeShow}}
	limited := []core.Filter{{Type: core.TypeMovie, MaxContentRating: "PG"}, {Type: core.TypeShow, MaxContentRating: "PG"}}
	live := []core.Title{{Key: core.MovieKey(900), Type: core.TypeMovie, Title: "Star Elsewhere", Released: released, SearchScore: 0.7, SearchOutside: true}}
	named := map[bool]int{}
	for _, query := range []string{"star", "starlight", "the star", "lone", "lone star", "night", "orla quill", "nothing here"} {
		for _, filters := range [][]core.Filter{all, limited} {
			for _, extra := range [][]core.Title{nil, live} {
				for _, at := range []struct{ offset, limit int }{{0, 1}, {0, 10}, {10, 10}, {30, 10}, {40, 10}, {80, 10}} {
					read := func(noTotal bool) (core.CanonicalSearchPage, *store.QueryStats) {
						measured, stats := store.WithQueryStats(core.WithSearchLocalOnly(ctx))
						page, _, err := c.StoredRootSearchPage(measured, query, types, filters, core.SearchPageOrder{NoTotal: noTotal},
							at.offset, at.limit, nil, slices.Clone(extra), nil, nil)
						if err != nil {
							t.Fatalf("%q: %v", query, err)
						}
						return page, stats
					}
					counted, _ := read(false)
					page, stats := read(true)
					name := fmt.Sprintf("%q from %d, %d filters limited %t, %d live", query, at.offset, at.limit, &filters[0] == &limited[0], len(extra))
					keys := func(p core.CanonicalSearchPage) (out []core.RatingKey) {
						for _, item := range p.Items {
							out = append(out, item.Key)
						}
						return out
					}
					if !slices.Equal(keys(page), keys(counted)) || page.Named != counted.Named {
						t.Fatalf("%s: %v named %t, want %v named %t", name, keys(page), page.Named, keys(counted), counted.Named)
					}
					more := counted.Total > at.offset+len(counted.Items) && len(counted.Items) > 0
					if got := page.Total > at.offset+len(page.Items); got != more || !page.NoTotal && page.Total != counted.Total {
						t.Fatalf("%s: total %d (none %t), want more %t of %d", name, page.Total, page.NoTotal, more, counted.Total)
					}
					named[page.Named]++
					for _, stmt := range stats.Statements() {
						if strings.Contains(stmt.SQL, "COUNT(CASE WHEN r.name_rank=") {
							t.Fatalf("%s: counted the matches", name)
						}
					}
				}
			}
		}
	}
	if named[true] == 0 || named[false] == 0 {
		t.Fatalf("the queries tell nothing about name evidence: %v", named)
	}
}

// "The Office" looks for names that start like it. Every other title that
// starts with "The" must not cost anything.
func TestStoredSearchReadsNoListItDoesNotNeed(t *testing.T) {
	steps := func(others int) int64 {
		c := newChunkTestCatalog(t)
		if store.DialectOf(c.db) != store.SQLite {
			t.Skip("SQLite's order of work")
		}
		ctx := t.Context()
		released := c.now().Add(-72 * time.Hour)
		titles := []core.Title{{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "The Office", Released: released}}
		for i := range others {
			titles = append(titles, core.Title{Key: core.MovieKey(int64(10 + i)), Type: core.TypeMovie, Title: fmt.Sprintf("The Other %d", i), Released: released})
		}
		if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
			t.Fatal(err)
		}
		// A server has statistics. Without them SQLite looks titles up by type.
		if _, err := c.db.ExecContext(ctx, "ANALYZE"); err != nil {
			t.Fatal(err)
		}
		if _, err := findByName(c, ctx, "office", []core.MediaType{core.TypeMovie}, UnmatchedTitleName, 1); err != nil {
			t.Fatal(err) // the names are read once, before anybody searches
		}
		store.CaptureStatementArgs(true)
		defer store.CaptureStatementArgs(false)
		measured, stats := store.WithQueryStats(core.WithSearchLocalOnly(ctx))
		page, _, err := c.StoredRootSearchPage(measured, "the office", []core.MediaType{core.TypeMovie}, []core.Filter{{Type: core.TypeMovie}},
			core.SearchPageOrder{NoTotal: true}, 0, 10, nil, nil, nil, nil)
		if err != nil || len(page.Items) != 1 || page.Items[0].Key != core.MovieKey(1) {
			t.Fatalf("page = %+v, %v", page, err)
		}
		var total int64
		for _, stmt := range stats.Statements() {
			if !strings.Contains(stmt.SQL, "catalog_titles t") {
				continue
			}
			n, err := store.SQLiteStatementSteps(ctx, c.db, stmt.SQL, stmt.Args[0])
			if err != nil {
				t.Fatal(err)
			}
			total += n
		}
		if total == 0 {
			t.Fatal("no page statement was measured")
		}
		return total
	}
	small, large := steps(300), steps(1500)
	if large > small+small/10 {
		t.Fatalf("a page takes %d steps beside 300 other titles and %d beside 1,500", small, large)
	}
}
