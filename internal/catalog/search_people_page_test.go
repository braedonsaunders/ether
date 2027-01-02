package catalog

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The page of somebody with many titles is the beginning of the list of all of them, for
// whoever asks, and the database is asked only about titles that can still be on it.
func TestPageOfSomebodyWithManyTitles(t *testing.T) {
	c := newChunkTestCatalog(t)
	db := c.db
	ctx := t.Context()
	random := rand.New(rand.NewPCG(12, 5))
	const films = 400
	var titles []core.Title
	for i := range films {
		title := core.Title{Key: core.MovieKey(int64(i + 1)), Type: core.TypeMovie, Title: fmt.Sprintf("Lake %d", i), Released: time.Unix(1_000_000_000, 0),
			Popularity: float64(random.IntN(4000)) / 20, VoteCount: random.IntN(20000), ContentRating: []string{"PG", "PG-13", "R", ""}[random.IntN(4)]}
		if i%40 == 0 {
			title.Title = "Orla Quint" // named like her
		}
		if i%9 == 0 {
			title.Released = time.Now().AddDate(1, 0, 0)
		}
		titles = append(titles, title)
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	for i := range films {
		for person, name := range map[int]string{42: "Orla Quint", 43: "Orla Quintero", 44: "Orla Quint"} {
			if person != 42 && random.IntN(5) > 0 {
				continue
			}
			kind := []string{"cast", "cast", "cast", "director", "writer"}[random.IntN(5)]
			if _, err := db.ExecContext(ctx, `INSERT INTO catalog_credits(key,person_tmdb,name,kind,ord,role) VALUES(?,?,?,?,?,?)`,
				core.MovieKey(int64(i+1)), person, name, kind, random.IntN(30), []string{"", "Self", "Somebody"}[random.IntN(3)]); err != nil {
				t.Fatal(err)
			}
		}
	}
	if ready, err := c.StoredSearchReady(ctx); err != nil || !ready {
		t.Fatalf("the search is not ready: %v", err)
	}
	affinity := map[core.RatingKey]int{}
	for range 60 {
		affinity[core.MovieKey(int64(1+random.IntN(films)))] = []int{core.AffinityViewer, core.AffinityServer}[random.IntN(2)]
	}
	most := int64(0)
	for name, viewer := range map[string]*core.User{"open": {ID: 7}, "PG-13": {ID: 8, MaxContentRating: "PG-13"}} {
		filters := []core.Filter{{Type: core.TypeMovie, MaxContentRating: viewer.MaxContentRating}}
		for _, watched := range []bool{false, true} {
			for _, query := range []string{"orla quint", "orla", "quint"} {
				page := func(noTotal bool, offset, limit int) (keys []core.RatingKey, asked int64) {
					t.Helper()
					ask, stats := store.WithQueryStats(core.WithSearchLocalOnly(core.WithCatalogViewer(ctx, viewer)))
					stats.TrackAllStatements()
					if watched {
						ask = core.WithSearchAffinity(ask, func(context.Context, []core.RatingKey) map[core.RatingKey]int { return affinity })
					}
					page, handled, err := c.StoredRootSearchPage(ask, query, []core.MediaType{core.TypeMovie}, filters, core.SearchPageOrder{NoTotal: noTotal}, offset, limit, nil, nil, nil, nil)
					if err != nil || !handled {
						t.Fatal(handled, err)
					}
					for _, title := range page.Items {
						keys = append(keys, title.Key)
					}
					for _, stmt := range stats.Statements() {
						if strings.HasPrefix(stmt.SQL, "SELECT t.key FROM json") {
							asked += stmt.Rows
						}
					}
					return keys, asked
				}
				all, _ := page(true, 0, 2*films)
				if len(all) < 50 {
					t.Fatalf("%s, %q: only %d titles", name, query, len(all))
				}
				for _, noTotal := range []bool{true, false} {
					for _, at := range [][2]int{{0, 1}, {0, 10}, {0, 30}, {10, 30}, {45, 10}} {
						got, asked := page(noTotal, at[0], at[1])
						if want := all[at[0]:min(len(all), at[0]+at[1])]; !slices.Equal(got, want) {
							t.Errorf("%s, watched %v, %q, %d from %d, without a total %v: %v, want %v", name, watched, query, at[1], at[0], noTotal, got, want)
						}
						if noTotal && at == [2]int{0, 30} {
							most = max(most, asked)
						}
					}
				}
			}
		}
	}
	if most == 0 || most > 60 {
		t.Errorf("for a page of 30 the database was asked about titles until %d might be seen", most)
	}
}
