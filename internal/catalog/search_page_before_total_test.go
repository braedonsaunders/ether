package catalog

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A page doesn't wait for a total that takes long: it says that more follows and
// that it knows no number. The count goes on, and the next page has it. Where
// the count is ready the answer is the one that waits.
func TestSearchPageGoesOutBeforeASlowTotal(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := core.WithSearchLocalOnly(t.Context())
	released := c.now().Add(-72 * time.Hour)
	var titles []core.Title
	for i := range 30 {
		titles = append(titles, core.Title{Key: core.MovieKey(int64(1 + i)), Type: core.TypeMovie, Title: fmt.Sprintf("The Pine %d", i), Released: released, Popularity: float64(i)},
			core.Title{Key: core.ShowKey(int64(1 + i)), Type: core.TypeShow, Title: fmt.Sprintf("Behind the Pine %d", i), Released: released, LastAirDate: released})
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	c.RunPostgresStoredLexicon(ctx)
	types := []core.MediaType{core.TypeMovie, core.TypeShow}
	filters := []core.Filter{{Type: core.TypeMovie}, {Type: core.TypeShow}}
	live := []core.Title{{Key: core.MovieKey(900), Type: core.TypeMovie, Title: "The Pine Elsewhere", Released: released, SearchScore: 0.7}}
	read := func(ctx context.Context, patience time.Duration, offset int, leading core.SearchLeadingResults, live ...core.Title) (core.CanonicalSearchPage, error) {
		page, _, err := c.StoredRootSearchPage(ctx, "the", types, filters, core.SearchPageOrder{TotalPatience: patience}, offset, 10, nil, slices.Clone(live), leading, nil)
		return page, err
	}
	same := func(what string, got, want core.CanonicalSearchPage) {
		t.Helper()
		keys := func(p core.CanonicalSearchPage) (out []core.RatingKey) {
			for _, item := range p.Items {
				out = append(out, item.Key)
			}
			return out
		}
		if !slices.Equal(keys(got), keys(want)) || got.Named != want.Named {
			t.Fatalf("%s: %v named %t, want %v named %t", what, keys(got), got.Named, keys(want), want.Named)
		}
	}
	const ample = time.Hour
	// Ready in time: everything as if it had waited, on every page.
	for offset := 0; offset <= 70; offset += 10 {
		for _, extra := range [][]core.Title{nil, live} {
			want, err := read(ctx, 0, offset, nil, extra...)
			if err != nil {
				t.Fatal(err)
			}
			got, err := read(ctx, ample, offset, nil, extra...)
			if err != nil {
				t.Fatal(err)
			}
			same(fmt.Sprint("from ", offset), got, want)
			if got.NoTotal || got.Total != want.Total || got.ExactTitlePrefix != want.ExactTitlePrefix {
				t.Fatalf("from %d: %d titles (no total %t), %d exact; want %d, %d", offset, got.Total, got.NoTotal, got.ExactTitlePrefix, want.Total, want.ExactTitlePrefix)
			}
		}
	}
	want, _ := read(ctx, 0, 0, nil)

	// A count that fails takes nothing from the page but its number.
	c.failSearchTotal = func() error { return errors.New("the database was busy") }
	got, err := read(ctx, ample, 0, nil)
	if err != nil || !got.NoTotal || got.Total != 11 {
		t.Fatalf("a failed count: %d titles, no total %t, %v", got.Total, got.NoTotal, err)
	}
	same("a failed count", got, want)
	c.failSearchTotal = nil

	// Held back: the page comes, without a number.
	hold := make(chan struct{})
	c.holdSearchTotal = func() { <-hold }
	c.searchTotals.m = nil
	got, err = read(ctx, 1, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	same("before the total", got, want)
	if !got.NoTotal || got.Total != 11 {
		t.Fatalf("before the total: %d titles, no total %t; want one more than the page and no total", got.Total, got.NoTotal)
	}
	// What may lead the page is asked with the total, never without it.
	asked := false
	got, err = read(ctx, 1, 0, func(_ context.Context, named bool, total int) ([]core.Title, error) {
		asked = !named && total == want.Total
		return nil, nil
	})
	if err != nil || !want.Named && (!asked || got.NoTotal) {
		t.Fatalf("a page that something may lead: asked with the total %t, no total %t, %v", asked, got.NoTotal, err)
	}
	// Somebody who has left waits for nothing.
	left, leave := context.WithCancel(ctx)
	leave()
	if _, err := read(left, ample, 0, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("after leaving: %v", err)
	}
	// One count goes on behind its page, for the whole server: the next is given
	// up when its page goes out.
	if len(c.lateTotal) != 1 {
		t.Fatalf("%d counts go on behind a page", len(c.lateTotal))
	}
	if got, err := read(ctx, 1, 10, nil); err != nil || !got.NoTotal {
		t.Fatalf("a second page beside it: no total %t, %v", got.NoTotal, err)
	}
	if len(c.lateTotal) != 1 {
		t.Fatalf("%d counts go on behind their pages", len(c.lateTotal))
	}
	close(hold)
	if idle := c.BackgroundIdle(); idle != nil {
		<-idle
	}
	// The count that went on has kept the total.
	c.searchTotals.mu.Lock()
	kept := len(c.searchTotals.m)
	c.searchTotals.mu.Unlock()
	if kept == 0 {
		t.Fatal("no total was kept")
	}
	if got, err = read(ctx, ample, 10, nil); err != nil || got.NoTotal || got.Total != want.Total {
		t.Fatalf("the next page: %d titles, no total %t, %v; want %d", got.Total, got.NoTotal, err, want.Total)
	}
}

// The count of episodes behind a page asks for each of them whether somebody
// waits. One that a request waits for itself doesn't.
func TestTotalStandsBackOnlyBehindItsPage(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("PostgreSQL has no pause for a read")
	}
	for _, behind := range []bool{false, true} {
		ctx := t.Context()
		if behind {
			ctx = context.WithValue(ctx, totalBehindPageKey{}, true)
		}
		condition, args, done, err := c.totalGivesWay(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if (condition != "") != behind || (len(args) != 0) != behind {
			t.Fatalf("behind its page %t: %q with %v", behind, condition, args)
		}
		done()
	}
}
