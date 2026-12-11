package frontend

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	prerollWait = 150 * time.Millisecond
	// Playback can keep preparing during a trailer, using its usual source
	// timeout. This outer bound also covers the adapter's selection lookup.
	prerollPreparationTimeout = 90 * time.Second
)

// PreparePreroll starts the feature while the adapter collects its clips.
// The returned check waits only for the remainder of the pre-roll budget.
// Even after that budget, the main play can join the same source flight.
func PreparePreroll(ctx context.Context, prepare func(context.Context) error) func() bool {
	deadline := time.Now().Add(prerollWait)
	result := make(chan error, 1)
	go func() {
		work, cancel := context.WithTimeout(context.WithoutCancel(ctx), prerollPreparationTimeout)
		defer cancel()
		result <- prepare(core.WithPrerollPreparation(work))
	}()
	return func() bool {
		select {
		case err := <-result:
			return !core.PrerollSourceFailed(err)
		default:
		}
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		select {
		case err := <-result:
			return !core.PrerollSourceFailed(err)
		case <-timer.C:
			return true
		case <-ctx.Done():
			return true
		}
	}
}

func PrerollPreparation(ctx context.Context) bool {
	return core.PrerollPreparation(ctx)
}

// SameTrailerTitle matches a movie across catalogues or libraries.
func SameTrailerTitle(feature, candidate Title) bool {
	a, b := feature.IDs, candidate.IDs
	return feature.Key == candidate.Key ||
		(a.TMDB != 0 && a.TMDB == b.TMDB) ||
		(a.IMDB != "" && a.IMDB == b.IMDB) ||
		(a.TVDB != 0 && a.TVDB == b.TVDB)
}
