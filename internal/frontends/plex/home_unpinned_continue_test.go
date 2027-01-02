package plex

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/personalize"
)

// A plugin library's own "continue" and "released" shelves take Home's Continue
// Watching and New Releases rows, which name no library. The pins still decide whether it shows, also when a
// Home with other pins is stored. A shelf the owner put on Home stays.
func TestHomeLeavesOutUnpinnedPluginStandInShelves(t *testing.T) {
	const continueID, releasedID, shelfID = "plugin:9:continue", "plugin:9:released", "plugin:9:shelf:featured"
	for _, stored := range []bool{false, true} {
		name := "built for each request"
		if stored {
			name = "stored"
		}
		t.Run(name, func(t *testing.T) {
			var engine *personalize.Engine
			f := newFixture(func(d *testServerDeps) {
				var err error
				engine, err = personalize.New(personalize.Options{
					DB: discoveryDB(t), Catalog: recommendationsCatalog{d.Catalog.(*fakeCatalog)}, State: d.State,
					RefreshEvery: -1, FlushEvery: time.Hour, MinRowItems: -1, Now: func() time.Time { return fixedNow },
				})
				if err != nil {
					t.Fatal(err)
				}
				d.Recommender = engine
				exp := &pluginShelfTestExperience{
					kindVideoHubExperience: &kindVideoHubExperience{Experience: d.experienceService(), withRows: true},
					read: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, view, _ string) ([]frontend.Row, error) {
						if view != "9" {
							return nil, nil
						}
						return []frontend.Row{
							{ID: continueID, Title: "Continue Watching", Items: kindClipItems()},
							{ID: releasedID, Title: "New Releases", Items: kindClipItems()},
							{ID: shelfID, Title: "Featured", Items: kindClipItems()},
						}, nil
					},
				}
				d.Experience = exp
				if stored {
					d.Experience = &revisionedPluginShelfExperience{pluginShelfTestExperience: exp, revision: "1"}
				}
			})
			t.Cleanup(engine.Close)
			defer f.srv.Close()
			if _, err := engine.SavePage(context.Background(), core.RowPage{Key: core.PageHome, ListOrder: true, Rows: []core.Row{
				{Source: core.RowSource{Kind: personalize.KindContinue}, Placement: core.RowPlacement{Mode: core.PlacementAuto}},
				{Source: core.RowSource{Kind: personalize.KindNewReleases}, Placement: core.RowPlacement{Mode: core.PlacementAuto}},
				{Source: core.RowSource{Kind: personalize.SourceShelf, Params: map[string]string{"shelf": "featured"}}, Placement: core.RowPlacement{Mode: core.PlacementAuto}},
			}}); err != nil {
				t.Fatal(err)
			}
			for i, tt := range []struct {
				pins string
				want []string
			}{
				{"1,9", []string{continueID, releasedID, shelfID}},
				{"1", []string{shelfID}},
				{"1,9", []string{continueID, releasedID, shelfID}},
			} {
				path := "/hubs/promoted?contentDirectoryID=1&pinnedContentDirectoryID=" + tt.pins + "&excludeContinueWatching=1&count=12"
				rec := f.get(t, path, "Accept", "application/json", "X-Plex-Product", "Plex Web", "X-Plex-Platform", "Chrome")
				var got []string
				for _, id := range hubIDs(t, rec.Body.Bytes()) {
					if id = rowHubID(id); id == continueID || id == releasedID || id == shelfID {
						got = append(got, id)
					}
				}
				if rec.Code != 200 || !slices.Equal(got, tt.want) {
					t.Errorf("request %d, pins %s: status %d, plugin rows %q, want %q", i+1, tt.pins, rec.Code, got, tt.want)
				}
				if !stored {
					continue
				}
				// One stored Home for each set of pins, so the second request
				// had one with other pins beside it.
				c := f.srv.homeCache()
				c.mu.Lock()
				entries := len(c.entries)
				c.mu.Unlock()
				if want := min(i+1, 2); entries != want {
					t.Errorf("request %d, pins %s: %d stored Homes, want %d", i+1, tt.pins, entries, want)
				}
			}
		})
	}
}
