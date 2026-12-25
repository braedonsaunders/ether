package plex

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// beginningCollections also tells the beginning of a collection, before anybody's limits.
type beginningCollections struct {
	*fakeCollections
	most int // titles of one collection that were read at once
}

func (c *beginningCollections) CollectionSelectionWindows(_ context.Context, _ *core.User, keys []core.RatingKey, limit int) (map[core.RatingKey]frontend.CollectionWindow, error) {
	out := map[core.RatingKey]frontend.CollectionWindow{}
	for _, key := range keys {
		all := c.items[key]
		out[key] = frontend.CollectionWindow{Items: slices.Clone(all[:min(limit, len(all))]), Whole: len(all) < limit}
		c.most = max(c.most, min(limit, len(all)))
	}
	return out, nil
}

func (c *beginningCollections) Items(ctx context.Context, u *core.User, key core.RatingKey, off, lim int) (core.Page, error) {
	page, err := c.fakeCollections.Items(ctx, u, key, off, lim)
	c.most = max(c.most, len(page.Items))
	return page, err
}

// A row of Home shows the first titles of its collection that the viewer may see. It has
// the same cards as if the whole collection was read, also when many of the first titles
// are not theirs, and it reads no more than it needs.
func TestHomeRowsReadTheBeginningOfACollection(t *testing.T) {
	const size = 700
	key := core.SmartKey(61)
	kid := core.User{ID: 3, Username: "kid", MaxContentRating: "PG"}
	for _, tc := range []struct {
		forbidden int // of the first titles
		size      int
		most      int // titles read at once
	}{
		{0, size, 39}, {20, size, 39}, {60, size, 390}, {600, size, size}, {size, size, size}, {0, 7, 7}, {5, 12, 12}, {0, 13, 13},
	} {
		t.Run(fmt.Sprintf("%d of %d are not theirs", tc.forbidden, tc.size), func(t *testing.T) {
			var cards [2][]string
			var more [2]bool
			for way := range 2 { // whole, and the beginning
				var cols *beginningCollections
				f := newFixture(func(d *testServerDeps) {
					fakes := d.Collections.(*fakeCollections)
					catalog := d.Catalog.(*fakeCatalog)
					var items []core.Title
					for i := range tc.size {
						title := core.Title{Key: core.MovieKey(int64(5000 + i)), Type: core.TypeMovie, Title: fmt.Sprint("Film ", i), ContentRating: "G", Year: 2001, Released: time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)}
						if i < tc.forbidden {
							title.ContentRating = "R"
						}
						catalog.titles[title.Key] = title
						items = append(items, title)
					}
					fakes.cols[key] = core.Collection{Key: key, Title: "Many", Kind: "smart", Type: core.TypeMovie, ChildCount: len(items)}
					fakes.items[key] = items
					cols = &beginningCollections{fakeCollections: fakes}
					if way == 1 {
						d.Collections = cols
					}
				})
				defer f.srv.Close()
				row := core.Hub{ID: "collection.61", Key: key, Title: "Many", Type: core.TypeMovie, Promoted: true, Items: cols.items[key][:min(12, tc.size)], More: tc.size > 12}
				f.srv.setRecommender(&fakeRecommender{home: []core.Hub{row}})
				ctx := withRequest(t.Context(), &Request{User: &kid, Format: 1, Product: "Plex Web"})
				spec := hubSpec{Hub: row}
				ctx = withHomeWindows(ctx)
				noteHomeCollections(ctx, []frontend.Hub{row})
				hub := f.srv.prepareHub(ctx, FromContext(ctx), spec, hubCtx{visible: 12}, f.srv.visibilityCtx(ctx)).paint(ctx)
				for _, card := range hub.Metadata {
					cards[way] = append(cards[way], card.Title)
				}
				more[way] = hub.More
				if way == 1 && cols.most != tc.most {
					t.Errorf("%d titles were read at once, want %d", cols.most, tc.most)
				}
			}
			if !slices.Equal(cards[0], cards[1]) || more[0] != more[1] {
				t.Errorf("the row has %q, more %t; from the whole collection %q, more %t", cards[1], more[1], cards[0], more[0])
			}
			if want := min(12, tc.size-tc.forbidden); len(cards[1]) != want {
				t.Errorf("%d cards, want %d", len(cards[1]), want)
			}
		})
	}
}
