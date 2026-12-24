package app

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// keptCatalogue answers Keep's questions about where a kept episode is now
// from what the catalogue holds: no provider is asked.
func (a *App) keptCatalogue() keep.Catalogue {
	return keep.Catalogue{
		Stories: func(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]keep.CatalogueStory, error) {
			titles, err := a.catalog.StoredStories(ctx, keys)
			out := make(map[core.RatingKey]keep.CatalogueStory, len(titles))
			for i := range titles {
				out[titles[i].Key] = keep.CatalogueStory{Show: titles[i].ShowKey, Story: keep.StoryOf(&titles[i])}
			}
			return out, err
		},
		Show: func(ctx context.Context, show core.RatingKey) (keep.Layout, error) {
			l, whole, keyed, err := a.catalog.StoredLayout(ctx, show)
			if errors.Is(err, core.ErrNotFound) {
				err = nil // it has nothing of the show, so nothing is told
			}
			if err != nil || len(l.Episodes) == 0 {
				return keep.Layout{}, err
			}
			out := keep.Layout{By: l.Order.Normalized().Source, Episodes: make(map[core.RatingKey]keep.Story, len(l.Episodes)), Whole: whole, Keyed: keyed}
			for _, e := range l.Episodes {
				out.Episodes[e.Key] = keep.StoryOf(&core.Title{Type: core.TypeEpisode, IDs: e.IDs, Season: e.Season, Episode: e.Episode, AbsoluteEpisode: e.Absolute, EpisodeOrder: l.Order})
			}
			return out, nil
		},
	}
}

// compareKept has the leader compare the show of a kept title with the
// catalogue. Nobody waits for the notification; the daily walk makes up for
// one that is lost.
func (a *App) compareKept(key core.RatingKey) {
	ctx, done, ok := a.workers.Enter(context.Background())
	if !ok {
		return
	}
	go func() {
		defer done()
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		runner.Compare(ctx, a.cluster, key)
	}()
}
