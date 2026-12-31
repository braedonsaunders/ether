package app

import (
	"context"
	"path/filepath"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// waitForPreviewCapacity waits until previews may read and decode. The one picture
// somebody points at only waits for a play that is starting: it takes no place among
// the conversions, which a film can keep for hours.
func (a *App) waitForPreviewCapacity(ctx context.Context, pointed bool) (context.Context, func(), error) {
	if pointed {
		ctx = core.WithPointedPreview(ctx)
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if !a.playback.PreviewPlaybackBusy() {
			job, release := ctx, func() {}
			if !pointed {
				var err error
				if job, release, err = a.transcoder.AcquireTranscodeSlot(ctx, transcode.SlotBackground); err != nil {
					return nil, nil, err
				}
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

// previewsAhead uses held bytes first. Playback decides whether the source
// can spare a request for a missing frame. Own stays unset until thumbnails
// for people's own files have been measured. It will be
// a.playback.OwnPreviewsWhile with a check of the setting and of
// a.transcoder.FitsPreviewAhead.
func (a *App) previewsAhead(c config.Config) transcode.PreviewAhead {
	return transcode.PreviewAhead{
		Spacing: a.previewSpacing(c),
		MayWork: func(video *core.StreamInfo) bool {
			return !a.playback.PreviewAheadPlaybackBusy() && a.transcoder.MayPreviewAhead(video)
		},
		MaySave:       func() bool { return a.cache == nil || a.cache.WithinLocalBudget() },
		WatchPlayback: a.playback.WatchPreviewAhead,
		HeldParts:     func(input string) int { return a.playback.HeldParts(input) },
		Held:          func(input string) (func(time.Duration) bool, bool) { return a.playback.HeldPreviews(input) },
		Playing:       a.playback.PreviewPlaying,
		Missing:       a.playback.PreviewsMissing,
		Stored:        a.storedPreviewAhead,
		Fetch:         a.playback.FetchPreview,
		Setup:         a.playback.FindPreviewSetup,
		HeldInput: func(ctx context.Context, input string, at time.Duration) (string, func(), error) {
			return a.playback.HeldPreviewInput(ctx, input, at)
		},
	}
}

// previewLinksAhead lets thumbnails load missing pieces of plain media links, such
// as those in .strm files. It stays off until that has been measured.
const previewLinksAhead = false

// Below this size even a few full sheets would compete for the whole share.
const minPreviewDiskBytes = 1 << 20

func seekPreviewCacheBudgets(cache config.Cache, settings config.Transcode) (media, previews int64, spacing time.Duration) {
	limit, legacy := cache.BudgetBytes, int64(transcode.DefaultPreviewDiskBytes)
	if !settings.SeekPreviews || !settings.SeekPreviewsAhead {
		return limit, legacy, 0
	}
	if cache.Storage == "shared" || limit <= 0 {
		return limit, legacy, previewsAheadEvery
	}
	share := min(legacy, limit/50)
	if share < minPreviewDiskBytes {
		return limit, legacy, 0
	}
	return limit - share, share, previewsAheadEvery
}

func newSeekPreviewDisk(dataDir string, c config.Config) *transcode.PreviewDisk {
	_, capacity, _ := seekPreviewCacheBudgets(c.Cache, c.Transcode)
	return transcode.NewPreviewDisk(filepath.Join(dataDir, "seek-previews-v1"), capacity, 0)
}

func (a *App) previewSpacing(c config.Config) time.Duration {
	if a.previewDisk == nil {
		return 0
	}
	_, _, spacing := seekPreviewCacheBudgets(c.Cache, c.Transcode)
	return spacing
}

// Use the same grid for ahead work and requested frames.
const previewsAheadEvery = core.TrickplayDefaultInterval

func (a *App) previewInput(ctx context.Context, input string) (string, func(), error) {
	// The spike source offers an owned local file, not a remote range URL.
	if a.spikeLibrary != nil && filepath.IsAbs(input) {
		return input, func() {}, nil
	}
	return a.playback.PreviewInput(ctx, input)
}
