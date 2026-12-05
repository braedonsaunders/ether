package app

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/plextv"
)

func TestMoviesPreviewMatchesVelaRowSnapshot(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "owner-token"); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, time.November, 20, 20, 0, 0, 0, time.Local)
	source := parityRowCandidates{
		{ID: "library.recent.1", Kind: "recently-added", Title: "Recently Added", Purpose: frontend.RowRecentlyAdded,
			Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &core.Title{Key: core.MovieKey(11), Type: core.TypeMovie, Title: "Newest movie"}}}},
		{ID: "movie.inprogress.1", Kind: "continue-watching", Title: "Continue Watching", Purpose: frontend.RowContinue,
			Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &core.Title{Key: core.MovieKey(12), Type: core.TypeMovie, Title: "Unfinished movie"}}}},
	}
	libraries := []experience.Library{{ID: 1, Type: core.TypeMovie}}
	vis := experienceVisibility(a.safety, a.catalog.CachedGet, nil, nil, libraries)
	active := func(context.Context, *core.User) bool { return true }
	rowService, err := experience.NewRowsService(experience.RowServiceDeps{
		Source: source, Visibility: vis, Receipts: a.frontends.velaExperience.receipts, RankedSource: true,
		Active:     active,
		AllowRow:   func(context.Context, *core.User, frontend.Row) bool { return true },
		AllowEntry: func(context.Context, *core.User, frontend.RowEntry) bool { return true },
		Situation: func(ctx context.Context, _ frontend.RowRequest) (core.HomeSituation, error) {
			return ctx.Value(experienceSituationKey{}).(core.HomeSituation), nil
		},
		Layout: func(ctx context.Context, req frontend.RowRequest, rows []frontend.Row) ([]frontend.Row, error) {
			sit := ctx.Value(experienceSituationKey{}).(core.HomeSituation)
			return experience.LayoutRows(ctx, a.personalize, libraries, req, sit, rows)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	service, err := experience.NewService(experience.ServiceDeps{
		Protocol: "vela", Active: a.users.ActiveUser,
		Get: func(ctx context.Context, _ *core.User, key core.RatingKey) (*core.Title, error) {
			return a.catalog.CachedGet(ctx, key)
		},
		Children: func(ctx context.Context, _ *core.User, key core.RatingKey) ([]core.Title, error) {
			return a.catalog.Children(ctx, key)
		},
		State: a.state, Rows: rowService, Visibility: vis, Search: experience.Search{Catalog: a.catalog.Search},
	})
	if err != nil {
		t.Fatal(err)
	}
	a.frontends.velaExperience = &surfaceExperience{Service: service, active: a.users.ActiveUser, protocol: "vela"}
	key := core.LibraryPage(1, "recommended")
	page := core.RowPage{Key: key, Length: core.PageLength{Rows: 2}, Rows: []core.Row{
		{ID: "raaaaaaaa", Source: core.RowSource{Kind: "recently-added"},
			Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 1}},
		{ID: "rbbbbbbbb", Source: core.RowSource{Kind: "continue-watching"},
			Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 2}},
	}}
	if _, err := a.personalize.SavePage(ctx, page); err != nil {
		t.Fatal(err)
	}
	exp := a.frontends.velaExperience
	req := frontend.RowRequest{Viewer: viewer, Placement: frontend.PlacementLibrary, ViewID: "1",
		Device: frontend.Device{ID: "real-web-device", Product: "Vela", Platform: "Web"}, Limit: 50}
	sit := situationFor(req)
	sit.Now, sit.Daypart, sit.Weekend = at, core.DaypartAt(at), core.IsWeekend(at)
	rows, err := exp.Service.SnapshotRows(rowSnapshotContext(exp.NoProviderWait(ctx), sit), req)
	if err != nil {
		t.Fatal(err)
	}
	preview, err := a.personalize.PreviewPage(ctx, viewer, key, core.PagePreviewRequest{Device: core.DeviceWeb, At: at, Count: 50})
	if err != nil {
		t.Fatal(err)
	}
	shown := slices.DeleteFunc(preview.Rows, func(row core.HomeRow) bool { return row.Ghost || row.PageFull })
	if len(rows) != 2 || len(shown) != len(rows) {
		t.Fatalf("visible preview rows = %d, Vela rows = %d, expected both fixture rows", len(shown), len(rows))
	}
	for i, row := range rows {
		want := make([]core.RatingKey, 0, len(row.Entries))
		for _, entry := range row.Entries {
			if entry.Title != nil {
				want = append(want, entry.Title.Key)
			}
		}
		got := make([]core.RatingKey, 0, len(shown[i].Items))
		for _, item := range shown[i].Items {
			got = append(got, item.Key)
		}
		if shown[i].HubID != row.ID || shown[i].RowID != row.Layout.Present.RowID || shown[i].Title != row.Title || !slices.Equal(got, want) {
			t.Fatalf("row %d preview = %s/%s %q %v; Vela = %s/%s %q %v", i, shown[i].HubID, shown[i].RowID, shown[i].Title, got, row.ID, row.Layout.Present.RowID, row.Title, want)
		}
		t.Logf("row %d: %s (%d titles in the same order)", i+1, row.Title, len(want))
	}
}

type parityRowCandidates []frontend.Row

func (rows parityRowCandidates) Rows(context.Context, frontend.RowRequest) ([]frontend.Row, error) {
	return cloneHomeRows(rows), nil
}
