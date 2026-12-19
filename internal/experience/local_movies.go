package experience

import (
	"context"
	"maps"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s *Service) localMovieLibraries(ctx context.Context, v *core.User) ([]core.Library, error) {
	if s.d.LocalMovieTitles == nil {
		return nil, nil
	}
	libs, err := s.readFilterLibraries(ctx, v)
	if err != nil {
		return nil, err
	}
	var local []core.Library
	for _, lib := range libs {
		sources := lib.BrowseSources()
		if lib.FolderOnly() && len(sources) == 1 && core.IsLocalCatalogueSource(sources[0]) &&
			searchScopeType(filterMediaType(lib), core.TypeMovie) && !lib.RulesBroken {
			local = append(local, lib)
		}
	}
	return local, nil
}

// localMovieTitles authorizes only the supplied keys against published local
// libraries. A catalogue row by itself does not prove local file membership.
func (s *Service) localMovieTitles(ctx context.Context, v *core.User, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	if s.d.LocalMovieTitles == nil {
		return nil, nil
	}
	var movies []core.RatingKey
	for _, key := range keys {
		if key.Kind() == core.KindMovie {
			movies = append(movies, key)
		}
	}
	if len(movies) == 0 {
		return nil, nil
	}
	libs, err := s.localMovieLibraries(ctx, v)
	if err != nil {
		return nil, err
	}
	out := make(map[core.RatingKey]core.Title)
	for _, lib := range libs {
		titles, err := s.readLocalMovies(ctx, v, lib, movies)
		if err != nil {
			return nil, err
		}
		maps.Copy(out, titles)
	}
	return out, nil
}

func (s *Service) readLocalMovies(ctx context.Context, v *core.User, lib core.Library, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	ctx = core.WithCatalogViewer(ctx, v)
	filter := s.libraryBrowseFilter(ctx, v, lib, core.Filter{Type: core.TypeMovie, MaxContentRating: v.MaxContentRating})
	filter.Type = core.TypeMovie
	out := make(map[core.RatingKey]core.Title)
	for batch := range slices.Chunk(keys, 200) {
		titles, err := s.d.LocalMovieTitles(ctx, v, filter, batch)
		if err != nil {
			return nil, err
		}
		maps.Copy(out, titles)
	}
	if s.d.StepAside != nil && len(out) > 0 {
		titles := slices.Collect(maps.Values(out))
		clear(out)
		for _, title := range s.d.StepAside.FilterAvailable(ctx, titles) {
			out[title.Key] = title
		}
	}
	return out, nil
}

func (s *Service) localMovieTitle(ctx context.Context, v *core.User, key core.RatingKey) (*core.Title, error) {
	rows, err := s.localMovieTitles(ctx, v, []core.RatingKey{key})
	if title, ok := rows[key]; ok {
		return &title, nil
	}
	return nil, err
}

// searchLocalMovies contributes only indexed title hits from local libraries
// the viewer can open. The ordinary catalogue search still owns remote hits.
func (s *Service) searchLocalMovies(ctx context.Context, v *core.User, query string, q frontend.ItemQuery, window int) ([]core.Title, error) {
	libs, err := s.localMovieLibraries(ctx, v)
	if err != nil || len(libs) == 0 {
		return nil, err
	}
	sources := make([]string, len(libs))
	for i, lib := range libs {
		sources[i] = lib.BrowseSources()[0]
	}
	hits, err := s.d.LocalMovieSearchMemberships(ctx, query, sources, window)
	if err != nil {
		return nil, err
	}
	var items []core.Title
	seen := make(map[core.RatingKey]bool)
	for i, lib := range libs {
		scores := hits[sources[i]]
		keys := slices.Collect(maps.Keys(scores))
		titles, err := s.readLocalMovies(ctx, v, lib, keys)
		if err != nil {
			return nil, err
		}
		for key, title := range titles {
			if !seen[key] {
				seen[key] = true
				title.SearchScore = scores[key]
				items = append(items, title)
			}
		}
	}
	return s.filterTitleCandidates(ctx, v, items, q)
}
