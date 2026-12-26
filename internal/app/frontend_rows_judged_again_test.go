package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/plextv"
)

// While titles change all the time, rows are made once. A caller that judges them
// again gets them as they are. A change of the settings refuses them to that one too.
func TestRowsOvertakenByChangedTitles(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "owner-token"); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	exp := a.frontends.designerExperience
	var titles int64
	var settings uint64
	settingsMove := false
	exp.rowRevision = nil
	exp.generation = func(context.Context) (int64, error) { titles++; return titles, nil }
	exp.rowConfigGen = func() uint64 {
		if settingsMove {
			settings++
		}
		return settings
	}
	req := frontend.RowRequest{Viewer: viewer, Placement: frontend.PlacementHome, Device: frontend.Device{ID: "tv"}, Limit: 12}
	if _, err := exp.cachedRows(ctx, req, false); err != nil || titles != 2 {
		t.Fatalf("rows for an ordinary caller: %v, the titles were looked at %d times", err, titles)
	}
	if _, err := exp.cachedRows(core.WithRowsJudgedAgain(ctx), req, false); err != nil {
		t.Fatalf("rows for a caller that judges them again: %v", err)
	}
	exp.rowMu.Lock()
	kept := len(exp.rowCache)
	exp.rowMu.Unlock()
	if kept != 0 {
		t.Fatalf("%d overtaken results kept", kept)
	}
	settingsMove = true
	if _, err := exp.cachedRows(core.WithRowsJudgedAgain(ctx), req, false); !errors.Is(err, frontend.ErrRowViewStale) {
		t.Fatalf("rows across a changed setting: %v", err)
	}
}

// After an update and during a sync titles are written all the time. An app without a check
// of its own, such as Silo, gets the rows that are finished, and nothing in them that the
// viewer may not see any more: not a title whose rating rose while they were made, none
// above limits that were lowered meanwhile, no row that is named after such a title, and
// no row at all when the account was closed. When the page itself moves, too, it is made
// again, but nobody is refused for that.
func TestFinishedRowsAreShownWhileTitlesAreWritten(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := t.Context()
	if _, err := a.db.ExecContext(ctx, `INSERT INTO auth_users(id,plex_id,username,is_owner,active,created_at,updated_at)
		VALUES(1,101,'owner',1,1,0,0),(2,102,'child',0,1,0,0)`); err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	film := func(n int64, rating string) core.Title {
		return core.Title{Key: core.MovieKey(n), IDs: core.IDs{TMDB: n}, Type: core.TypeMovie, Title: fmt.Sprint("Film ", n), ContentRating: rating, Popularity: 9, VoteCount: 500, Rating: 7, Released: time.Now().AddDate(-2, 0, 0)}
	}
	var keys []string
	for n := range int64(8) {
		rating := "G"
		if n%2 == 1 {
			rating = "PG"
		}
		if err := a.catalog.UpsertDetailedTitle(ctx, film(9000+n, rating)); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, core.MovieKey(9000+n).String())
	}
	c, err := a.collections.CreateSpec(ctx, core.CollectionSpec{Name: "Eight films", MediaType: "movie", Sources: []core.CollectionSource{{Kind: "titles", Keys: keys}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.personalize.SavePage(ctx, core.RowPage{Key: core.PageHome, ListOrder: true, Rows: []core.Row{{ID: "raaaaaaaa", Source: core.RowSource{Kind: "collection", Params: map[string]string{"collection": fmt.Sprint(c.ID)}},
		Placement: core.RowPlacement{Mode: core.PlacementAuto, Audience: core.Audience{Mode: core.AudienceEveryone}}}}}); err != nil {
		t.Fatal(err)
	}
	raw, err := a.newSurfaceExperience("silo")
	if err != nil {
		t.Fatal(err)
	}
	exp := raw.(*surfaceExperience)
	exp.rowRevision = nil
	rating := func(want string) {
		t.Helper()
		u, err := a.users.User(ctx, 2)
		if err == nil && u.MaxContentRating != want {
			err = a.users.SetManagedViewerMaxRating(ctx, 2, u.MaxContentRating, want)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		while  func() // happens while the rows are made
		films  int
		looks  int64
		layout bool
	}{
		{name: "other titles are written", while: func() {}, films: 8, looks: 2},
		{name: "a rating rises", while: func() {
			if err := a.catalog.UpsertDetailedTitle(ctx, film(9000, "R")); err != nil {
				t.Fatal(err)
			}
		}, films: 7, looks: 2},
		{name: "limits are lowered", while: func() { rating("G") }, films: 3, looks: 2},
		{name: "the page moves as well", while: func() {}, films: 3, looks: 6, layout: true},
	} {
		if tc.name != "the page moves as well" {
			rating("PG")
		}
		viewer, err := a.users.PolicyUser(ctx, 2)
		if err != nil {
			t.Fatal(err)
		}
		var looks int64
		exp.generation = func(context.Context) (int64, error) {
			if looks++; looks == 2 {
				tc.while()
			}
			return looks, nil
		}
		exp.layoutGen = func() uint64 {
			if !tc.layout {
				return 0
			}
			looks++
			return uint64(looks)
		}
		req := frontend.RowRequest{Viewer: viewer, Placement: frontend.PlacementHome, Device: frontend.Device{ID: "tv " + tc.name}, Limit: 12}
		rows, err := exp.cachedRows(ctx, req, false)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		films := 0
		for _, row := range rows {
			if row.Title == "Eight films" {
				films = len(row.Entries)
			}
		}
		if films != tc.films || !tc.layout && looks != tc.looks {
			t.Errorf("%s: %d films, want %d; %d looks at the titles, want %d", tc.name, films, tc.films, looks, tc.looks)
		}
		if exp.rowMu.Lock(); len(exp.rowCache) != 0 {
			t.Errorf("%s: rows that were overtaken are kept", tc.name)
		}
		exp.rowMu.Unlock()
	}
	// Rows with other names, as the suggestions make them.
	viewer, err := a.users.PolicyUser(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	entry := film(9002, "G")
	named := func(id string) frontend.Row {
		return frontend.Row{ID: id, Title: id, Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &entry}}}
	}
	seen, err := exp.rowsSeenNow(ctx, frontend.RowRequest{Viewer: viewer, Placement: frontend.PlacementHome, Device: frontend.Device{ID: "tv"}}, []frontend.Row{
		named("home.because." + core.MovieKey(9004).String()), named("home.because." + core.MovieKey(9001).String()), named("home.llm.1"), named("home.trending"),
		named("home.because." + core.LocalKey(77).String()), {ID: "visit", Key: "because." + core.MovieKey(9001).String(), Entries: named("").Entries}})
	var ids []string
	for _, row := range seen {
		ids = append(ids, row.ID)
	}
	if want := []string{"home.because." + core.MovieKey(9004).String(), "home.trending"}; err != nil || !slices.Equal(ids, want) {
		t.Errorf("rows named after a title: %q, want %q, %v", ids, want, err)
	}
	if _, err := a.db.ExecContext(ctx, `UPDATE auth_users SET active=0 WHERE id=2`); err != nil {
		t.Fatal(err)
	}
	if rows, err := exp.rowsSeenNow(ctx, frontend.RowRequest{Viewer: viewer, Placement: frontend.PlacementHome, Device: frontend.Device{ID: "tv"}}, []frontend.Row{named("home.trending")}); err == nil && len(rows) > 0 {
		t.Errorf("a closed account sees %d rows", len(rows))
	}
}
