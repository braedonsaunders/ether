package personalize

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func samplePublication(viewerID int64, at time.Time, title string) *userModel {
	card := core.Title{
		Key: core.MovieKey(3), Title: title, Type: core.TypeMovie, LibraryID: 19,
		ThumbPath: "/wide.jpg", EnforcementRating: "PG",
		KindPresentation: &core.KindTitlePresentation{
			ViewerActions: &[]string{},
			DetailFacts:   &[]core.KindDetailFact{{Field: "edition", Label: "Edition", Value: "First"}},
		},
	}
	return &userModel{
		builtAt: at, publishedInputAt: at, taste: &Taste{UserID: viewerID, BuiltAt: at},
		rows: []*candRow{{id: "sample", items: []candItem{{t: card}}}},
	}
}

func TestOlderModelRefreshWaitsForUpgrade(t *testing.T) {
	ctx := t.Context()
	url, pg := store.NewTestPostgresTarget(t)
	opts := store.Options{URL: url, DataDir: t.TempDir(), Logger: quietLogger()}
	if !pg {
		legacy := store.WithMigrationCeiling(ctx, map[string]int{"state_watch_played": 0})
		db, _, err := store.OpenWith(legacy, opts)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		opts.OnlineUpgrade = true
	}
	db, _, err := store.OpenWith(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	finish := store.TrackUpgradeWork(db)
	defer finish()
	if !store.UpgradeProgress(ctx, db).Pending() {
		t.Fatal("no pending upgrade")
	}
	// Hold the worker so a premature request cannot escape observation.
	e, err := New(Options{DB: db, Catalog: newFakeCatalog(testNow), Ready: make(chan struct{}), RefreshEvery: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	viewer := &core.User{ID: 7}
	model := samplePublication(viewer.ID, e.now(), "Saved")
	if _, err := e.publishRecommendationModel(ctx, viewer.ID, model, nil); err != nil {
		t.Fatal(err)
	}
	if served := e.readyViewerModel(ctx, viewer); served == nil || len(served.rows) != 1 || e.BackgroundBusy() != 0 {
		t.Fatal("expected the saved rows without a rebuild during upgrade")
	}
	finish()
	if !pg {
		if err := store.FinishOnlineUpgrade(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	if served := e.readyViewerModel(ctx, viewer); served == nil || len(served.rows) != 1 || e.BackgroundBusy() != 1 {
		t.Fatal("first read after upgrade did not queue a refresh alongside the saved rows")
	}
}

func TestPublicationInvalidatesAndReloadsOnAnotherNode(t *testing.T) {
	h := newHarness(t, nil)
	peer, err := New(h.e.opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(peer.Close)
	ctx := t.Context()
	const viewerID = 7
	for _, title := range []string{"Original", "Updated"} {
		prior := peer.RecommendationRevision(viewerID)
		revision, err := h.e.publishRecommendationModel(ctx, viewerID, samplePublication(viewerID, testNow, title), nil)
		if err != nil {
			t.Fatal(err)
		}
		if current := peer.RecommendationRevision(viewerID); current != revision || current <= prior {
			t.Fatalf("peer kept revision %d after publication %d (prior %d)", current, revision, prior)
		}
		model, err := peer.loadPublishedModel(ctx, viewerID)
		if err != nil || model == nil || model.version != revision || len(model.rows) != 1 {
			t.Fatalf("peer model did not reload: %+v, %v", model, err)
		}
		card := model.rows[0].items[0].t
		if card.Title != title || card.LibraryID != 19 || card.ThumbPath != "/wide.jpg" || card.EnforcementRating != "PG" ||
			card.KindPresentation == nil || card.KindPresentation.ViewerActions == nil ||
			card.KindPresentation.DetailFacts == nil || len(*card.KindPresentation.DetailFacts) != 1 || (*card.KindPresentation.DetailFacts)[0].Value != "First" {
			t.Fatalf("published title lost fields: %+v", card)
		}
	}
}

func TestDegradedEmptyModelKeepsGoodPublication(t *testing.T) {
	h := newHarness(t, nil)
	ctx := t.Context()
	const viewerID = 7
	good := samplePublication(viewerID, testNow, "Last good")
	revision, err := h.e.publishRecommendationModel(ctx, viewerID, good, nil)
	if err != nil {
		t.Fatal(err)
	}
	failed := &userModel{degraded: true, taste: &Taste{UserID: viewerID}, rows: []*candRow{{id: "empty"}}}
	if _, err := h.e.publishRecommendationModel(ctx, viewerID, failed, good); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("degraded publication error = %v", err)
	}
	if current := h.e.RecommendationRevision(viewerID); current != revision {
		t.Fatalf("failed build changed revision %d to %d", revision, current)
	}
	got, err := h.e.loadPublishedModel(ctx, viewerID)
	if err != nil || got == nil || got.rows[0].items[0].t.Title != "Last good" {
		t.Fatalf("last good publication missing: %+v, %v", got, err)
	}
}

func TestCanceledRebuildStillPublishes(t *testing.T) {
	ready := make(chan struct{})
	h := newHarness(t, func(o *Options) { o.Ready = ready })
	viewer := &core.User{ID: 7}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if err := h.e.Rebuild(ctx, viewer); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled request returned %v", err)
	}
	h.e.mu.Lock()
	flight := h.e.flights[viewer.ID]
	h.e.mu.Unlock()
	if flight == nil || flight == completedModelFlight {
		t.Fatal("rebuild did not leave a queued model")
	}

	close(ready)
	wait, cancelWait := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelWait()
	select {
	case <-flight.done:
		if flight.err != nil {
			t.Fatal(flight.err)
		}
	case <-wait.Done():
		t.Fatal(wait.Err())
	}
	if model, err := h.e.loadPublishedModel(wait, viewer.ID); err != nil || model == nil {
		t.Fatalf("detached build did not publish: %v", err)
	}
}

// A model published by a build with older row rules is stale however recent
// it is, so the first Home after an upgrade rebuilds it instead of serving
// its rows until ModelTTL. A newer build's model is left alone: two versions
// of a rolling upgrade must not rebuild each other's models in turn.
func TestModelPublishedUnderOlderRulesIsRebuilt(t *testing.T) {
	for _, tc := range []struct {
		name  string
		rules int
		stale bool
	}{
		{"older build", modelRules - 1, true},
		{"this build", modelRules, false},
		{"newer build", modelRules + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, nil)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			viewer := &core.User{ID: 7}
			published := samplePublication(viewer.ID, testNow, "Published")
			published.rules = tc.rules
			if _, err := h.e.publishRecommendationModel(ctx, viewer.ID, published, nil); err != nil {
				t.Fatal(err)
			}
			// The upgraded process starts with nothing in memory.
			upgraded, err := New(h.e.opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(upgraded.Close)
			served := upgraded.readyViewerModel(ctx, viewer)
			if served == nil || served.rules != tc.rules || len(served.rows) != 1 {
				t.Fatalf("first Home did not get the published model: %+v", served)
			}
			if !tc.stale {
				upgraded.mu.Lock()
				flight := upgraded.flights[viewer.ID]
				upgraded.mu.Unlock()
				if flight != nil {
					t.Fatal("a current model was queued for a rebuild")
				}
				return
			}
			// That request alone queued the rebuild; later ones get its result.
			for rebuilt := served; rebuilt == nil || rebuilt.version <= served.version || rebuilt.rules != modelRules; {
				select {
				case <-ctx.Done():
					t.Fatal("model was not rebuilt under the current rules")
				case <-time.After(10 * time.Millisecond):
				}
				rebuilt = upgraded.readyViewerModel(ctx, viewer)
			}
		})
	}
}
