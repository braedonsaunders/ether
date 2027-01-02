package mediabrowser

import (
	"context"
	"math/rand/v2"
	"net/http"
	"strconv"
	"sync"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/lru"
)

// childShuffles keeps the seed of each shuffled listing an app is paging
// through, so its pages neither repeat nor skip a title.
type childShuffles struct {
	mu    sync.Mutex
	seeds *lru.Cache[string, uint64]
}

// seed draws a new shuffle for a first page and returns the listing's
// current one for later pages.
func (s *childShuffles) seed(listing string, first bool) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seeds == nil {
		s.seeds = lru.New(lru.Options[string, uint64]{MaxEntries: 1024})
	}
	if !first {
		if seed, ok := s.seeds.Get(listing); ok {
			return seed
		}
	}
	seed := rand.Uint64()
	s.seeds.Add(listing, seed)
	return seed
}

// listChildren lists a parent's titles. Shuffle on a show, season, album or
// playlist asks for its children with SortBy=Random and plays them in the
// order returned, so the whole list is shuffled before the page is cut.
// Collections (SortRandom) are shuffled by the experience layer.
func (i *instance) listChildren(ctx context.Context, r *http.Request, v *frontend.Viewer, key frontend.RatingKey, q frontend.ItemQuery) (frontend.Page, error) {
	if !sortByRandom(r) || q.Sort == frontend.SortRandom || q.Limit <= 0 || q.StartAt != 0 || q.AdjacentTo != 0 {
		return i.host.Experience.Children(ctx, v, device(r), key, q)
	}
	offset, limit := q.Offset, q.Limit
	q.Sort, q.Desc, q.SeriesTitleSort, q.EpisodeTitleTieBreak = "", false, false, false
	q.Offset, q.Limit = 0, maxPageOffset
	page, err := i.host.Experience.Children(ctx, v, device(r), key, q)
	if err != nil {
		return page, err
	}
	listing := strconv.FormatInt(v.ID, 10) + ":" + randomBrowseScope(r, ids.RatingKeyGUID(key))
	order := rand.New(rand.NewPCG(i.shuffles.seed(listing, offset == 0), 0)).Perm(len(page.Items))
	start := min(max(offset, 0), len(order))
	order = order[start:min(start+limit, len(order))]
	page.Items = pickShuffled(page.Items, order)
	page.PlaylistItemIDs = pickShuffled(page.PlaylistItemIDs, order)
	page.PlaylistOccurrences = pickShuffled(page.PlaylistOccurrences, order)
	return page, nil
}

// pickShuffled returns items in the given order. A list which does not
// cover the page (no playlist entries) stays empty.
func pickShuffled[T any](items []T, order []int) []T {
	out := make([]T, 0, len(order))
	for _, at := range order {
		if at >= len(items) {
			return nil
		}
		out = append(out, items[at])
	}
	return out
}
