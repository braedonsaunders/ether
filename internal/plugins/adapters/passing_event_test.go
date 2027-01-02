package adapters_test

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
)

// A plugin that is away for a moment must not empty the similar row
// for an hour, nor be asked again by every opening. The failure rests
// thirty seconds (answered at once as not available, shared by all who
// ask), then one new try is made, and a good answer after that is
// shown and kept.
func TestPassingRelatedPluginErrorIsNotAMiss(t *testing.T) {
	ctx := context.Background()
	h, id := seedRelatedMusicHarness(t)
	now := time.Unix(1_700_000_000, 0)
	defer adapters.SetRelatedNow(func() time.Time { return now })()
	calls := 0
	h.rt.routes["/ether/v1/kinds/music/related"] = func(plugins.Request) (plugins.Response, error) {
		calls++
		if calls <= 2 {
			return plugins.Response{Status: 503}, nil
		}
		return plugins.Response{Status: 200, Body: []byte(`{"items":[{"id":"ar-2","level":"artist","title":"Neighbour"}]}`)}, nil
	}
	artist, _, err := h.items.GetByRef(ctx, core.NewItemRef(id, "music", "ar-1"))
	if err != nil {
		t.Fatal(err)
	}
	ask := func() ([]core.Title, error) {
		_, titles, e := h.catalog.Related(ctx, artist.Key, "similar", 10, math.MaxInt64)
		return titles, e
	}
	for i := range 10 {
		if _, err := ask(); !errors.Is(err, core.ErrNotAvailable) {
			t.Fatalf("opening %d within the rest: %v, want not available", i, err)
		}
	}
	if calls != 1 {
		t.Fatalf("ten openings within thirty seconds made %d requests, want 1", calls)
	}
	now = now.Add(31 * time.Second)
	if _, err := ask(); !errors.Is(err, core.ErrNotAvailable) || calls != 2 {
		t.Fatalf("first opening after the rest: err %v, calls %d, want one new try", err, calls)
	}
	if _, err := ask(); !errors.Is(err, core.ErrNotAvailable) || calls != 2 {
		t.Fatalf("opening inside the second rest: err %v, calls %d, want not available from the kept failure", err, calls)
	}
	now = now.Add(31 * time.Second)
	titles, err := ask()
	if err != nil || calls != 3 {
		t.Fatalf("opening after the plugin recovered: err %v, calls %d", err, calls)
	}
	if len(titles) != 1 || titles[0].Title != "Neighbour" {
		t.Fatalf("recovered answer = %v, want the Neighbour row", titles)
	}
	if titles, err := ask(); err != nil || len(titles) != 1 || calls != 3 {
		t.Fatalf("kept answer: titles %v, err %v, calls %d", titles, err, calls)
	}
}
