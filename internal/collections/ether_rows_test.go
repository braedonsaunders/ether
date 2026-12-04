package collections

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestEtherRowSeedEditReset(t *testing.T) {
	ctx := context.Background()
	s := &Service{db: stampsDB(t), now: time.Now, kinds: NewKindRegistry()}
	info := core.RowSourceInfo{Kind: "trending", Title: "Trending"}
	if err := s.RegisterEtherRow(info, nil); err != nil {
		t.Fatal(err)
	}
	src := core.CollectionSource{Kind: EtherRowSource(info.Kind)}
	seed := func() {
		t.Helper()
		if err := s.EnsureEtherRow(ctx, "ether-row-trending", info.Title, src); err != nil {
			t.Fatal(err)
		}
	}
	seed()
	sp, err := s.GetSpec(ctx, "ether-row-trending")
	if err != nil || !sp.BuiltIn || sp.BrowseInApps || sp.Sort != "source" {
		t.Fatalf("seed: %+v, %v", sp, err)
	}
	sp.Sort, sp.Limit = "title", 1
	saved, err := s.UpdateSpec(ctx, sp.ID, *sp)
	if err != nil {
		t.Fatal(err)
	}
	seed()
	edited, err := s.GetSpec(ctx, saved.ID)
	if err != nil || edited.Sort != "title" || edited.Limit != 1 {
		t.Fatalf("second seed overwrote changes: %+v, %v", edited, err)
	}
	reset, err := s.ResetEtherRow(ctx, sp.ID)
	if err != nil || reset.Sort != "source" || reset.Limit != 0 || reset.RatingKey != sp.RatingKey {
		t.Fatalf("reset: %+v, %v", reset, err)
	}
	if err := s.DeleteSpec(ctx, sp.ID); !errors.Is(err, ErrBuiltIn) {
		t.Fatalf("delete: %v", err)
	}
}

func TestEtherRowFiltersBeforeSortAndLimit(t *testing.T) {
	s := &Service{}
	titles := []core.Title{
		{Key: core.MovieKey(10), Type: core.TypeMovie, Title: "Zoo", Genres: []string{"Drama"}},
		{Key: core.MovieKey(11), Type: core.TypeMovie, Title: "A Comedy", Genres: []string{"Comedy"}},
		{Key: core.MovieKey(12), Type: core.TypeMovie, Title: "Apple", Genres: []string{"Drama"}},
	}
	sp := core.CollectionSpec{MediaType: MediaMixed, Match: MatchAll, Sort: "title", Limit: 1,
		Rules: []core.CollectionRule{{Field: "genre", Op: "is", Value: json.RawMessage(`"Drama"`)}}}
	got, err := s.FilterEtherRow(context.Background(), sp, nil, time.Now(), titles)
	if err != nil || len(got) != 1 || got[0].Key != titles[2].Key {
		t.Fatalf("filtered: %+v, %v", got, err)
	}
}
