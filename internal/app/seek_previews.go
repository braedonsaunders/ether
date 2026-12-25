package app

import (
	"context"
	"path/filepath"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func (a *App) waitForPreviewCapacity(ctx context.Context) (context.Context, func(), error) {
	for {
		if !a.playback.PreviewPlaybackBusy() {
			job, release, err := a.transcoder.AcquireTranscodeSlot(ctx, transcode.SlotBackground)
			if err != nil {
				return nil, nil, err
			}
			if !a.playback.PreviewPlaybackBusy() {
				job, cancel := context.WithCancel(job)
				go func() {
					tick := time.NewTicker(100 * time.Millisecond)
					defer tick.Stop()
					for {
						select {
						case <-job.Done():
							return
						case <-tick.C:
							if a.playback.PreviewPlaybackBusy() {
								cancel()
								return
							}
						}
					}
				}()
				return job, func() { cancel(); release() }, nil
			}
			release()
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// previewsAhead has the worker for previews nobody has asked for make them from
// what playback has brought here, while nothing else needs the processor, and
// of the rest from the title's service, while no play needs that.
func (a *App) previewsAhead(c config.Config) transcode.PreviewAhead {
	return transcode.PreviewAhead{
		Spacing:   previewsAheadSpacing(c),
		WholeFilm: previewsWholeFilm(c),
		MayWork: func(video *core.StreamInfo) bool {
			return !a.playback.PreviewPlaybackBusy() && a.transcoder.MayPreviewAhead(video)
		},
		HeldParts: func(input string) int { return a.playback.HeldParts(input) },
		Held:      func(input string) (func(time.Duration) bool, bool) { return a.playback.HeldPreviews(input) },
		HeldInput: func(ctx context.Context, input string, at time.Duration) (string, func(), error) {
			return a.playback.HeldPreviewInput(ctx, input, at)
		},
		SpareReady: func(input string) (now, ever bool) { return a.playback.SpareReadReady(input) },
		SpareInput: func(ctx context.Context, input string, at time.Duration) (string, func(), bool, error) {
			return a.playback.SparePreviewInput(ctx, input, at)
		},
	}
}

// previewsAheadSpacing takes any number that is no choice in the settings,
// as a file written by hand can hold, for off.
func previewsAheadSpacing(c config.Config) time.Duration {
	switch n := c.Transcode.SeekPreviewsNearby; n {
	case 10, 30, 60:
		return time.Duration(n) * time.Second
	}
	return 0
}

func previewsWholeFilm(c config.Config) time.Duration {
	switch n := c.Transcode.SeekPreviewsWholeFilm; n {
	case 1, 2, 5:
		return time.Duration(n) * time.Minute
	}
	return 0
}

func (a *App) previewInput(ctx context.Context, input string) (string, func(), error) {
	// The spike source offers an owned local file, not a remote range URL.
	if a.spikeLibrary != nil && filepath.IsAbs(input) {
		return input, func() {}, nil
	}
	return a.playback.PreviewInput(ctx, input)
}
