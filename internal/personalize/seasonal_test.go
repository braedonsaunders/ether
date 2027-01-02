package personalize

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

func TestSeasonalSlotOmittedOutsideHoliday(t *testing.T) {
	h := newHarness(t, nil)
	user := &core.User{ID: 1}
	plan := compilePage(core.RowPage{Key: core.PageHome, ListOrder: true, Rows: []core.Row{{
		ID: "rseasonal",
		Source: core.RowSource{
			Kind: core.RowSourceSeasonal, Seasonal: core.DefaultSeasonal("CA"),
		},
		Placement: core.RowPlacement{Mode: core.PlacementAuto},
	}}}, true, user.ID, nil)
	hc := core.NewHubContext(time.Date(2026, time.June, 15, 12, 0, 0, 0, time.UTC), "", "", "")
	r := plan.byRow["rseasonal"]
	if r.active(user.ID, hc) || r.seasonalCollectionAt(user.ID, hc) != "" {
		t.Fatal("Seasonal was eligible for the page and a collection fetch outside its window")
	}
	if rows := h.e.pageRows(context.Background(), plan, emptyModel(), nil, user, ""); len(rows) != 0 {
		t.Fatalf("Seasonal produced %d rows outside its window", len(rows))
	}
}

// christmasTMDB knows one keyword, and six films that have it: movieKey(8, 0) and on.
func christmasTMDB(t *testing.T) *tmdb.Client {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var results []map[string]any
		switch {
		case r.URL.Path == "/search/keyword":
			results = append(results, map[string]any{"id": 207317, "name": "christmas"})
		case r.URL.Path == "/discover/movie" && r.URL.Query().Get("with_keywords") == "207317":
			for i := range 6 {
				results = append(results, map[string]any{"id": 9001 + i, "title": fmt.Sprint("Christmas ", i), "vote_count": 5000, "vote_average": 7, "release_date": "2010-12-01"})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"page": 1, "total_pages": 1, "total_results": len(results), "results": results})
	}))
	t.Cleanup(server.Close)
	client := tmdb.New("fixture", quietLogger(), tmdb.WithBaseURL(server.URL), tmdb.WithMaxRetries(0))
	t.Cleanup(client.Close)
	return client
}

// A holiday that uses Ether's own list has a row on Home, the first time too, when that
// list isn't stored yet.
func TestSeasonalRowShowsEthersOwnList(t *testing.T) {
	christmas := time.Date(2026, time.December, 26, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { return christmas }
	for name, wait := range map[string]bool{"preview": true, "Home": false} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db := store.OpenTest(t)
			client := christmasTMDB(t)
			cat, err := catalog.New(db, nil, config.Catalog{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(cat.Close)
			cat.SetNow(now)
			for i := range 6 {
				if err := cat.UpsertTitle(ctx, core.Title{Key: movieKey(8, i), Type: core.TypeMovie, Title: fmt.Sprint("Christmas ", i), Released: christmas.AddDate(-10, 0, 0),
					VoteCount: 5000, Popularity: float64(9 - i)}, true); err != nil {
					t.Fatal(err)
				}
			}
			h := newHarness(t, func(o *Options) {
				if o.Collections, err = collections.New(db, cat, quietLogger(), collections.WithNow(now), collections.WithTMDB(client)); err != nil {
					t.Fatal(err)
				}
			})
			h.clock.Set(christmas)
			seasonal := prow(core.RowSourceSeasonal, core.PlacementPinned, 1)
			seasonal.Source.Seasonal = &core.SeasonalConfig{Holidays: []core.SeasonalHoliday{{ID: "christmas", Enabled: true, DaysAfter: 2}}}
			mustSavePage(t, h.e, rpage(core.PageHome, seasonal))
			user, hc := &core.User{ID: 7}, hubContext(christmas, core.DeviceTV)
			var rows []*candRow
			for range 2 {
				rows, _ = h.e.ownerRows(ctx, user, hc, "", h.e.planFor(ctx, user.ID, surfHome), wait, nil)
				if idle := h.e.BackgroundIdle(); idle != nil {
					<-idle // the build behind the first page
				}
			}
			if len(rows) != 1 || len(rows[0].items) != 6 {
				t.Fatalf("%d rows on 26 December, want one with six films", len(rows))
			}
		})
	}
}

// oneCollection has the collection 1 and no other.
type oneCollection struct{ storedCollections }

func (*oneCollection) LayoutRowInputRevision(_ context.Context, _ *core.User, id string) (string, error) {
	if id != "1" {
		return "", core.ErrNotFound
	}
	return "one", nil
}

// A page that must not fetch the holiday's list leaves out that one, and no other when the
// collection that the owner chose for the holiday is gone.
func TestSeasonalIsLeftOutAlone(t *testing.T) {
	christmas := time.Date(2026, time.December, 26, 12, 0, 0, 0, time.UTC)
	for name, holiday := range map[string]core.SeasonalHoliday{
		"Ether's own list":          {ID: "christmas", Enabled: true, DaysAfter: 2},
		"a collection that is gone": {ID: "christmas", Enabled: true, DaysAfter: 2, CollectionID: "99"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, func(o *Options) {
				cat, cols := o.Catalog.(*fakeCatalog), &oneCollection{}
				cols.rows = []core.CollectionRow{{CollectionID: "1", Hub: core.Hub{ID: "collection.1", Title: "Mine", Type: core.TypeMovie,
					Items: []core.Title{cat.titles[movieKey(8, 1)], cat.titles[movieKey(9, 1)]}}}}
				o.Collections = cols
			})
			h.clock.Set(christmas)
			seasonal := prow(core.RowSourceSeasonal, core.PlacementPinned, 2)
			seasonal.Source.Seasonal = &core.SeasonalConfig{Holidays: []core.SeasonalHoliday{holiday}}
			mustSavePage(t, h.e, rpage(core.PageHome, prow(KindCollectionPrefix+"1", core.PlacementPinned, 1), seasonal))
			ctx := context.WithValue(t.Context(), homeLeadReadKey{}, true)
			user, hc := &core.User{ID: 7}, hubContext(christmas, core.DeviceTV)
			rows, _ := h.e.ownerRows(ctx, user, hc, "", h.e.planFor(ctx, user.ID, surfHome), true, nil)
			if len(rows) != 1 || rows[0].kind != KindCollectionPrefix+"1" {
				t.Fatalf("%d rows beside the holiday that was left out", len(rows))
			}
		})
	}
}
