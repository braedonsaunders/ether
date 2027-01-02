package pluginitems

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// "Nothing found" stops a double tap on Play for ten seconds. Everything
// else is held back for the full minute.
func TestNothingFoundHoldsPlayBriefly(t *testing.T) {
	page := context.Background()
	play := core.WithIndexerPurpose(page, core.IndexerPurposePlayback)
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	s, _ := openTestService(t, Options{Now: func() time.Time { return now }})
	if _, err := s.UpsertKind(page, "community.books", 10, sampleBookDecl(), false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertItems(page, "community.books", "book", []core.KindItem{
		{ID: "series-1", Level: "series", Title: "Series"},
		{ID: "book-1", Level: "book", ParentID: "series-1", Title: "Paper Harbor", Playable: true},
	}); err != nil {
		t.Fatal(err)
	}
	ref := core.NewItemRef("community.books", "book", "book-1")
	check := func(when string, ctx context.Context, held bool) {
		t.Helper()
		_, _, candidates := s.GetPartCandidates(ctx, ref, nil)
		_, _, _, winner := s.GetPartResolutionForOpen(ctx, ref, nil)
		if errors.Is(candidates, core.ErrNotAvailable) != held || errors.Is(winner, core.ErrNotAvailable) != held {
			t.Errorf("%s: candidates %v, winner %v, want held=%v", when, candidates, winner, held)
		}
	}
	if err := s.SaveNegativePartResolution(play, ref, nil, ""); err != nil {
		t.Fatal(err)
	}
	now = now.Add(9 * time.Second)
	check("Play after 9 s", play, true)
	now = now.Add(2 * time.Second)
	check("Play after 11 s", play, false)
	check("warm-up after 11 s", core.WithUnattendedSearch(play), true)
	check("page after 11 s", page, true)
	now = now.Add(50 * time.Second)
	check("page after 61 s", page, false)

	// A track's first miss is free. After the second, each Play that asked
	// again and found nothing starts the ten seconds anew.
	for range 2 {
		if err := s.SaveTrackPartMiss(play, ref, nil, ""); err != nil {
			t.Fatal(err)
		}
	}
	check("track after two misses", play, true)
	now = now.Add(11 * time.Second)
	check("track, Play after 11 s", play, false)
	if err := s.SaveTrackPartMiss(play, ref, nil, ""); err != nil {
		t.Fatal(err)
	}
	check("track after another miss", play, true)
}

// The second press within the hold gets the reason the plugin gave at the first, and a
// later miss without one clears it.
func TestNothingFoundKeepsThePluginsReason(t *testing.T) {
	ctx := core.WithIndexerPurpose(context.Background(), core.IndexerPurposePlayback)
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	s, _ := openTestService(t, Options{Now: func() time.Time { return now }})
	ref := core.NewItemRef("community.books", "book", "book-1")
	for _, want := range []string{"No source holds this yet", ""} {
		if err := s.SaveNegativePartResolution(ctx, ref, nil, want); err != nil {
			t.Fatal(err)
		}
		_, _, candidates := s.GetPartCandidates(ctx, ref, nil)
		_, _, _, winner := s.GetPartResolutionForOpen(ctx, ref, nil)
		for _, err := range []error{candidates, winner} {
			var reason *core.PluginNotAvailableError
			if !errors.Is(err, core.ErrNotAvailable) || errors.As(err, &reason) != (want != "") || want != "" && reason.Message != want {
				t.Fatalf("remembered as %v (%+v), want the reason %q", err, reason, want)
			}
		}
	}
	part := 1
	for range 2 {
		if err := s.SaveTrackPartMiss(ctx, ref, &part, "Not released here"); err != nil {
			t.Fatal(err)
		}
	}
	var reason *core.PluginNotAvailableError
	if _, _, err := s.GetPartCandidates(ctx, ref, &part); !errors.As(err, &reason) || reason.Message != "Not released here" {
		t.Fatalf("a track's miss is remembered as %v", err)
	}
}
