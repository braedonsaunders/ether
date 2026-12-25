package catalog

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The first page asks the policy about the titles it found. Every list gives
// the titles, ranks and scores of the statement with the policy in each read.
func TestAdmittedPostingsAreThoseOfOneStatement(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("PostgreSQL reads the lists in one fixed statement")
	}
	ctx := t.Context()
	released := c.now().Add(-72 * time.Hour)
	ratings := []string{"G", "PG", "PG-13", "R", "NC-17", ""}
	names := []string{"The Star %d", "Star %d", "Lone Star %d", "Starlight %d", "The Starling and the Star %d", "Over the Moon %d"}
	var titles []core.Title
	for i := range 3 * storedPostingCompleteRead {
		title := core.Title{Key: core.MovieKey(int64(1000 + i)), Type: core.TypeMovie, Title: fmt.Sprintf(names[i%len(names)], i), Year: 1990 + i%30,
			Released: released, Popularity: float64(i * 7 % 300), VoteCount: i * 13 % 5000, ContentRating: ratings[i*5%7%len(ratings)]}
		switch {
		case i%5 == 0:
			title.Key, title.Type = core.ShowKey(int64(1000+i)), core.TypeShow
		case i%9 == 1:
			title.CollectionID, title.CollectionName = int64(70+i%2), []string{"The Star Collection", "Lone Star Collection"}[i%2]
		}
		if i%400 == 3 {
			title.Genres = []string{"Rare"}
		}
		titles = append(titles, title)
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	both := func(f core.Filter) []core.Filter {
		movie, show := f, f
		movie.Type, show.Type = core.TypeMovie, core.TypeShow
		return []core.Filter{movie, show}
	}
	policies := map[string][]core.Filter{
		"all":        both(core.Filter{}),
		"films only": {{Type: core.TypeMovie}},
		"to PG":      both(core.Filter{MaxContentRating: "PG"}),
		"not R":      both(core.Filter{ExcludeContentRatings: []string{"R", "NC-17"}}),
		"few":        both(core.Filter{Genres: []string{"Rare"}}),
		"none":       both(core.Filter{Genres: []string{"Nobody Has This"}}),
	}
	types := []core.MediaType{core.TypeMovie, core.TypeShow}
	answered, asked, series := map[string]int{}, 0, 0
	for _, query := range []string{"the", "star", "the star", "lone star", "starl", "s", "star 1995", "stra", "moon", "over the moon"} {
		arms, err := c.storedPostingArms(ctx, parseSearchQuery(query), types, false, false)
		if err != nil {
			t.Fatal(err)
		}
		arms = childArmsBelowRoots(rootNameArms(arms))
		if len(arms) == 0 {
			t.Fatalf("%q has no lists", query)
		}
		for _, arm := range arms {
			if arm.franchise {
				series++
			}
		}
		for name, filters := range policies {
			policy, args, err := c.searchRootAdmission(ctx, filters, "t.key")
			if err != nil {
				t.Fatal(err)
			}
			for _, prefix := range []int{1, 10, 60, 700} {
				hits, ok, err := c.admittedPostings(ctx, arms, policy, args, prefix)
				if err != nil {
					t.Fatal(err)
				}
				asked++
				if !ok {
					continue
				}
				answered[name]++
				source := c.renderStoredPostingRanks(ctx, arms, policy, args, prefix, false)
				rows, err := c.db.QueryContext(ctx, "SELECT key,MAX(name_rank),MAX(score) FROM ("+source.sql+") GROUP BY key", source.args...)
				if err != nil {
					t.Fatal(err)
				}
				var want []core.TitleSearchKey
				for rows.Next() {
					var hit core.TitleSearchKey
					if err := rows.Scan(&hit.Key, &hit.NameRank, &hit.Score); err != nil {
						t.Fatal(err)
					}
					want = append(want, hit)
				}
				if err := rows.Err(); err != nil {
					t.Fatal(err)
				}
				rows.Close()
				slices.SortFunc(want, func(a, b core.TitleSearchKey) int { return cmp.Compare(a.Key, b.Key) })
				if !slices.Equal(hits, want) {
					got, _ := json.Marshal(hits)
					expected, _ := json.Marshal(want)
					t.Fatalf("%q, %s, first %d:\n got %.2000s\nwant %.2000s", query, name, prefix, got, expected)
				}
			}
		}
	}
	if series == 0 {
		t.Fatal("no query reads the names of film series")
	}
	for name := range policies {
		if answered[name] == 0 && name != "few" && name != "none" {
			t.Errorf("%s: never answered", name)
		}
	}
	total := 0
	for _, n := range answered {
		total += n
	}
	if total == asked {
		t.Error("a policy that admits few titles was never left to SQL")
	}
}
