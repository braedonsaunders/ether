package discovery

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestLocalizedTitlesOfAFullHomeStayCached(t *testing.T) {
	d := &Features{Localize: func(_ context.Context, title *core.Title, _ string) (*core.Title, error) {
		out := *title
		out.PosterPath = "/localized.jpg"
		return &out, nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.Run(ctx)

	const titles = 900
	missing := func() int {
		n := 0
		for i := 1; i <= titles; i++ {
			got := d.CachedLocalized(&core.Title{Key: core.RatingKey(i), Type: core.TypeMovie, PosterPath: "/original.jpg"}, "fr-FR")
			if got == nil || got.PosterPath != "/localized.jpg" {
				n++
			}
		}
		return n
	}
	for deadline := time.Now().Add(5 * time.Second); missing() > 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d titles still lose their localized artwork", missing(), titles)
		}
	}
	if n := missing(); n != 0 {
		t.Fatalf("%d titles were evicted by their own page", n)
	}
}
