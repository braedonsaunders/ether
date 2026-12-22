package personalize

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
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

func TestIdleViewerModelReloadsCommittedRows(t *testing.T) {
	h := newHarness(t, nil)
	ctx := t.Context()
	const idle, active, building int64 = 7, 8, 9
	revisions := make(map[int64]uint64)
	for _, id := range []int64{idle, active, building, genericID} {
		v, err := h.e.publishRecommendationModel(ctx, id, samplePublication(id, testNow, "First"), nil)
		if err != nil {
			t.Fatal(err)
		}
		revisions[id] = v
		h.e.readPublishedModel(ctx, id)
	}
	h.clock.Set(testNow.Add(idleViewerModelAge - time.Second))
	h.e.readPublishedModel(ctx, active)
	h.e.mu.Lock()
	// Hold a model refresh open across the idle sweep.
	h.e.flights[building] = &flight{}
	first := h.e.models[idle]
	h.e.pageModels = map[int64]pageModel{idle: {minute: testNow.Unix() / 60, model: first}}
	h.e.mu.Unlock()
	defer func() {
		h.e.mu.Lock()
		delete(h.e.flights, building)
		h.e.mu.Unlock()
	}()
	if first == nil {
		t.Fatal("viewer model was never resident")
	}
	h.clock.Set(testNow.Add(idleViewerModelAge))
	h.e.pruneMemos(h.clock.Now())
	h.e.mu.Lock()
	removed := h.e.models[idle] == nil && h.e.pageModels[idle].model == nil
	kept := h.e.models[active] != nil && h.e.models[building] != nil && h.e.models[genericID] != nil
	h.e.mu.Unlock()
	if !removed || !kept {
		t.Fatalf("idle model released %t, active/shared/refreshing models kept %t", removed, kept)
	}

	epoch := core.HomeWorkEpoch()
	h.e.readPublishedModel(ctx, idle)
	if core.HomeWorkEpoch() != epoch {
		t.Fatal("restoring the same publication invalidated other Home responses")
	}
	h.e.mu.Lock()
	reloaded := h.e.models[idle]
	h.e.mu.Unlock()
	if reloaded == nil || reloaded == first || reloaded.version != revisions[idle] || reloaded.rows[0].items[0].t.Title != "First" {
		t.Fatalf("returning viewer did not get the same committed rows: %+v", reloaded)
	}

	h.clock.Set(testNow.Add(2 * idleViewerModelAge))
	h.e.pruneMemos(h.clock.Now())
	updated, err := h.e.publishRecommendationModel(ctx, idle, samplePublication(idle, h.clock.Now(), "Current"), nil)
	if err != nil {
		t.Fatal(err)
	}
	h.e.readPublishedModel(ctx, idle)
	h.e.mu.Lock()
	latest := h.e.models[idle]
	h.e.mu.Unlock()
	if latest == nil || latest.version != updated || latest.rows[0].items[0].t.Title != "Current" {
		t.Fatalf("returning viewer missed a newer publication: %+v", latest)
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
