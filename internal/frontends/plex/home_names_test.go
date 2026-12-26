package plex

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// openedCollections counts how often a collection is opened with all its titles.
type openedCollections struct {
	*fakeCollections
	opened  int
	broken  core.RatingKey // can't be read
	private core.RatingKey // somebody else's
	mixed   core.RatingKey // only its titles tell what it is
}

func (c *openedCollections) Get(ctx context.Context, u *core.User, key core.RatingKey) (*core.Collection, error) {
	c.opened++
	switch key {
	case c.broken:
		return nil, errors.New("the disk is gone")
	case c.private:
		return nil, core.ErrNotFound
	}
	return c.fakeCollections.Get(ctx, u, key)
}

// namedCollections can also tell their names without that.
type namedCollections struct {
	*openedCollections
	fails bool
}

func (c namedCollections) CollectionNames(_ context.Context, _ *core.User, keys []core.RatingKey) (map[core.RatingKey]core.Collection, error) {
	if c.fails {
		return nil, errors.New("the disk is gone")
	}
	names := map[core.RatingKey]core.Collection{}
	for _, key := range keys {
		if col, ok := c.cols[key]; ok && key != c.broken && key != c.private && key != c.mixed {
			names[key] = core.Collection{Key: key, Title: col.Title, Type: col.Type}
		}
	}
	return names, nil
}

// What is noted of the collections on a finished Home is the same whether their names are
// read together or each is opened with all its titles, which can be thousands. One that
// can't be read, or isn't the viewer's, stays unknown.
func TestHomeNotesTheNamesOfCollectionsWithoutTheirTitles(t *testing.T) {
	key := func(id int64) core.RatingKey { return core.SmartKey(id) }
	for name, tc := range map[string]struct {
		broken, private, mixed core.RatingKey
		fails                  bool
		opened                 int
		unknown                bool
	}{
		"all can be told":            {},
		"one can't be read":          {broken: key(2), opened: 1, unknown: true},
		"one is not theirs":          {private: key(2), opened: 1, unknown: true},
		"only its titles tell":       {mixed: key(2), opened: 1},
		"the names can't be read":    {fails: true, opened: 4},
		"neither names nor that one": {fails: true, broken: key(3), opened: 4, unknown: true},
	} {
		t.Run(name, func(t *testing.T) {
			page := &model.MediaContainer{}
			cols := &fakeCollections{cols: map[core.RatingKey]core.Collection{}}
			for id := int64(1); id <= 4; id++ {
				cols.cols[key(id)] = core.Collection{Key: key(id), Title: "Collection " + key(id).String(), Type: core.TypeMovie, ChildCount: 1800}
				page.Hub = append(page.Hub, model.Hub{HubIdentifier: "collection." + key(id).String(), Key: "/library/collections/" + key(id).String() + "/children"})
			}
			note := func(limited, together bool) (homeShows, int) {
				opened := &openedCollections{fakeCollections: cols, broken: tc.broken, private: tc.private, mixed: tc.mixed}
				f := newFixture(func(d *testServerDeps) {
					d.Collections = opened
					if together {
						d.Collections = namedCollections{opened, tc.fails}
					}
				})
				defer f.srv.Close()
				kid := &frontend.User{ID: 3, Username: "kid", MaxContentRating: "PG"}
				ctx := withRequest(t.Context(), &Request{User: kid, Format: model.JSON})
				return f.srv.collectHomeShows(ctx, kid, page, nil, limited), opened.opened
			}
			each, all := note(true, false)
			got, opened := note(true, true)
			if all != 4 || len(each.collections) != 4 {
				t.Fatalf("%d of %d collections opened one by one", all, len(each.collections))
			}
			if !maps.Equal(got.collections, each.collections) || !slices.Equal(slices.Sorted(slices.Values(got.unknown)), slices.Sorted(slices.Values(each.unknown))) || (len(got.unknown) > 0) != tc.unknown {
				t.Errorf("noted %v, unknown %q, and by opening each %v, unknown %q", got.collections, got.unknown, each.collections, each.unknown)
			}
			if opened != tc.opened {
				t.Errorf("%d were opened with all their titles, want %d", opened, tc.opened)
			}
			// Their names matter to nobody without limits.
			if _, opened := note(false, true); opened != 0 {
				t.Errorf("without limits %d were opened", opened)
			}
		})
	}
}
