package app

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// movieNamesakePages is how much of TMDB's answer for one name and year is read.
const movieNamesakePages = 3

// movieNamesake answers Keep's rankings: does TMDB have a film other than wanted that is
// called title, with its article as it is written, and came out in year? The local
// catalogue was asked before. Where that year has more films of such a name than
// movieNamesakePages hold, one of the rest can be it: the release is not worth the
// risk. Without TMDB the catalogue decides alone.
func (a *App) movieNamesake(ctx context.Context, wanted core.RatingKey, title string, year int) (bool, error) {
	if !core.KeepWork(ctx) {
		return false, core.ErrSourceUnavailable
	}
	if a.tmdb == nil || !a.tmdb.HasKey() {
		return false, nil
	}
	for n := 1; n <= movieNamesakePages; n++ {
		page, err := a.tmdb.SearchMoviesByYear(ctx, title, n, year)
		if err != nil {
			return false, err
		}
		for _, m := range page.Results {
			if core.MovieKey(m.ID) == wanted || tmdbYear(m.ReleaseDate) != year {
				continue
			}
			for _, name := range []string{m.Title, m.OriginalTitle} {
				if _, written := releaseparse.MatchTitles(name, title); written {
					return true, nil
				}
			}
		}
		if page.TotalPages <= n {
			return false, nil
		}
	}
	return true, nil
}
