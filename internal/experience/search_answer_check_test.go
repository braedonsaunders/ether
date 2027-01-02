package experience

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type keysPolicy struct{ denied []core.RatingKey }

func (p keysPolicy) Allowed(_ *core.User, title *core.Title) bool {
	return !slices.Contains(p.denied, title.Key)
}

// Whatever the index hands back, a search answers only with titles that the
// check behind lists and pages lets through, in every app.
func TestSearchAnswersPassTheLastCheck(t *testing.T) {
	viewer := &core.User{ID: 3}
	allowed, denied, show := core.MovieKey(1), core.MovieKey(2), core.ShowKey(5)
	found := []core.Title{
		{Key: allowed, Type: core.TypeMovie, Title: "Open"},
		{Key: denied, Type: core.TypeMovie, Title: "Closed"},
		{Key: core.EpisodeKey(5, 1, 1), Type: core.TypeEpisode, ShowKey: show, Title: "Closed by its series"},
		{Key: core.EpisodeKey(6, 1, 1), Type: core.TypeEpisode, ShowKey: core.ShowKey(6), Title: "Open episode"},
		{Key: core.MovieKey(4), Type: core.TypeMovie, Title: "Adult", Adult: true},
	}
	for _, protocol := range []core.Protocol{"", "jellyfin", "emby", "silo", "vela", "plex", "stremio"} {
		s := &Service{d: ServiceDeps{
			Protocol:  protocol,
			Active:    func(context.Context, int64) (*core.User, error) { return viewer, nil },
			Libraries: []Library{{ID: 1, Type: core.TypeMovie}, {ID: 2, Type: core.TypeShow}},
			Visibility: Visibility{Policy: keysPolicy{[]core.RatingKey{denied, show}}, SectionFor: func(core.MediaType) (int, bool) { return 1, true },
				GetTitle: func(context.Context, core.RatingKey) (*core.Title, error) {
					t.Error("reads the series one by one")
					return nil, core.ErrNotFound
				}},
			CachedGetMany: func(_ context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
				out := map[core.RatingKey]core.Title{}
				for _, key := range keys {
					out[key] = core.Title{Key: key, Type: core.TypeShow}
				}
				return out, nil
			},
			PageExclusions: func(context.Context, *core.User, core.MediaType) LibraryPageExclusions {
				return LibraryPageExclusions{}
			},
			StoredRootSearchPage: func(context.Context, string, []core.MediaType, []core.Filter, core.SearchPageOrder, int, int, []core.StoredPluginSearchRank, []core.Title,
				core.SearchLeadingResults, func(context.Context, []core.Title) ([]core.Title, error)) (core.CanonicalSearchPage, bool, error) {
				return core.CanonicalSearchPage{Items: slices.Clone(found), Total: len(found)}, true, nil
			},
		}}
		want := []core.RatingKey{allowed, core.EpisodeKey(6, 1, 1)}
		types := []core.MediaType{core.TypeMovie, core.TypeShow, core.TypeEpisode}
		page, err := s.Search(t.Context(), viewer, core.Device{}, "closed", frontend.ItemQuery{Types: types, Limit: 10})
		if err != nil {
			t.Fatalf("%q: %v", protocol, err)
		}
		var got []core.RatingKey
		for _, item := range page.Page.Items {
			got = append(got, item.Key)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%q: %v, want %v", protocol, got, want)
		}
		resolved, err := s.indexedResolvedTitles(t.Context(), viewer, "closed", types, 10)
		if err != nil || len(resolved) != len(want) {
			t.Errorf("%q: the hub search has %d titles, %v, want %d", protocol, len(resolved), err, len(want))
		}
	}
}
