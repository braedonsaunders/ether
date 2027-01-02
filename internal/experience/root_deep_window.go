package experience

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

const deepRootBatch = 1000

// deepRootPage answers a page far down a list of episodes from several
// libraries. Each library is read forward in its own order, a batch at a time,
// and only the page itself is kept: an app that scrolls this far was told
// before that the list is empty.
func (s *Service) deepRootPage(ctx context.Context, v *core.User, device core.Device, q frontend.ItemQuery, sources []rootSource) (core.Page, error) {
	type cursor struct {
		id    string
		query frontend.ItemQuery
		items []core.Title
		total int // -1 when the library doesn't know it exactly
		done  bool
	}
	out := core.Page{Items: []core.Title{}, TotalExact: true}
	fill := func(c *cursor) error {
		page, err := s.LibraryItems(ctx, v, device, c.id, c.query)
		if err != nil {
			return err
		}
		if c.query.Offset == 0 {
			out.Total += page.Total
			out.TotalExact = out.TotalExact && page.TotalExact
			if c.total = page.Total; !page.TotalExact {
				c.total = -1
			}
		}
		c.items = page.Items
		c.query.Offset += c.query.Limit
		// A batch can be short because the viewer may not see some of it.
		c.done = c.total >= 0 && c.query.Offset >= c.total || c.total < 0 && len(page.Items) == 0
		c.query.NoTotal, c.query.CheapTotal = true, false
		if q.Sort.IsLastViewed() || q.Sort == core.SortUpdated {
			return nil
		}
		return s.sortTitles(ctx, c.items, q)
	}
	first := func(a, b core.Title) bool {
		pair := []core.Title{a, b}
		if q.Sort.IsLastViewed() || q.Sort == core.SortUpdated {
			SortBrowseTimes(pair, q)
		} else {
			frontend.SortBrowseTitles(pair, q)
		}
		return pair[0].Key == a.Key
	}
	cursors := make([]cursor, len(sources))
	for i, source := range sources {
		source.query.SeekOnly, source.query.Offset, source.query.Limit = false, 0, deepRootBatch
		cursors[i].id, cursors[i].query = source.id, source.query
		if err := fill(&cursors[i]); err != nil {
			return core.Page{}, err
		}
	}
	seen := make(map[core.RatingKey]bool)
	for at := 0; len(out.Items) < q.Limit; {
		next := -1
		for i := range cursors {
			c := &cursors[i]
			for len(c.items) == 0 && !c.done {
				if err := fill(c); err != nil {
					return core.Page{}, err
				}
			}
			if len(c.items) > 0 && (next < 0 || !first(cursors[next].items[0], c.items[0])) {
				next = i
			}
		}
		if next < 0 {
			break
		}
		title := cursors[next].items[0]
		cursors[next].items = cursors[next].items[1:]
		if seen[title.Key] {
			// It is in more than one library, and each of them counted it.
			continue
		}
		seen[title.Key] = true
		if at >= q.Offset {
			out.Items = append(out.Items, title)
		}
		at++
	}
	// One title can be in several libraries, so their sum is no exact total.
	out.TotalExact = false
	if n := q.Offset + len(out.Items); len(out.Items) > 0 && out.Total <= n {
		out.Total = n
		if slices.ContainsFunc(cursors, func(c cursor) bool { return len(c.items) > 0 || !c.done }) {
			out.Total++
		}
	}
	return out, nil
}
