package availability

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// A title page refuses a carried opening whose releases no longer qualify,
// while listings read the published gate. The next review must close it even
// when the walk is not due, so the listing stops offering a page that 404s.
func TestRefusedCarriedGateLeavesListingsAtNextReview(t *testing.T) {
	x := setup(t)
	t.Cleanup(x.s.Close)
	ctx := t.Context()
	x.c.Availability.Monitor = false
	x.c.Availability.Verify = true
	x.c.Availability.MovieMode = config.ModePlayable

	c, err := catalog.New(x.s.db, nil, x.c.Catalog, nil, catalog.WithNow(func() time.Time { return x.now }))
	if err != nil {
		t.Fatal(err)
	}
	x.s.d.Catalog = c
	movie := x.cat.titles[core.MovieKey(1)]
	if err := c.UpsertTitle(ctx, movie, true); err != nil {
		t.Fatal(err)
	}
	feed := x.f.sources[0]
	if err := x.s.openGate(ctx, x.s.currentGatePolicy(), movie.Key, feed.ID, x.now.Unix()); err != nil {
		t.Fatal(err)
	}
	release := x.release("old")
	release.Name = movie.Title
	if err := x.s.remember(ctx, feed, movie, release, x.s.policy()); err != nil {
		t.Fatal(err)
	}

	// The indexer's settings change, so its retained releases stop counting.
	feed.Generation += "-changed"
	x.f.sources = []core.ReleaseFeed{feed}
	policy := x.s.currentGatePolicy()

	listed := func() int {
		t.Helper()
		f, err := x.s.PagingFilter(ctx, core.Filter{Type: core.TypeMovie})
		if err != nil {
			t.Fatal(err)
		}
		page, err := c.Browse(ctx, core.BrowseQuery{Filter: f, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		return len(page.Items)
	}
	if n := listed(); n != 1 {
		t.Fatalf("listing had %d titles before the review, want the carried one", n)
	}

	// The walk finished moments ago and is not due for an hour.
	x.s.carryReview = gateCarryReview{policy: policy, next: x.now.Add(time.Hour)}
	if _, err := x.s.reviewCarriedGates(ctx); err != nil {
		t.Fatal(err)
	}
	if n := listed(); n != 1 {
		t.Fatalf("an idle walk changed the listing to %d titles", n)
	}

	if got := x.s.FilterDiscovery(ctx, []core.Title{movie}); len(got) != 0 {
		t.Fatal("the title page admitted releases from the indexer's old settings")
	}
	if closed, err := x.s.reviewCarriedGates(ctx); err != nil || !closed {
		t.Fatalf("review after the refusal: closed=%v err=%v", closed, err)
	}
	if n := listed(); n != 0 {
		t.Fatalf("listing still offers %d titles whose page is refused", n)
	}
	if left := x.s.takeCarryRefusals(carryReviewBatch); len(left) != 0 {
		t.Fatalf("reviewed refusals stayed queued: %v", left)
	}
}
