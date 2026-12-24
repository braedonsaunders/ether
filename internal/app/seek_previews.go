package app

import (
	"context"
	"path/filepath"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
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
				job, cancel := cancelPreviewWhen(job, a.playback.PreviewPlaybackBusy)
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

func previewsAheadSpacing(c config.Config) time.Duration {
	return time.Duration(c.Transcode.SeekPreviewsNearby) * time.Second
}

func cancelPreviewWhen(job context.Context, busy func() bool) (context.Context, context.CancelFunc) {
	job, cancel := context.WithCancel(job)
	go func() {
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-job.Done():
				return
			case <-tick.C:
				if busy() {
					cancel()
					return
				}
			}
		}
	}()
	return job, cancel
}

// previewAheadCapacity admits a preview nobody has asked for. It never waits,
// and besides a starting play it also leaves the processor to a conversion
// that has fallen behind.
func (a *App) previewAheadCapacity(ctx context.Context) (context.Context, func(), error) {
	return admitPreviewAhead(ctx, func() bool {
		return a.playback.PreviewPlaybackBusy() || a.transcoder.EncodeBehind()
	}, a.transcoder.TryBackgroundSlot)
}

func admitPreviewAhead(ctx context.Context, busy func() bool, slot func(context.Context) (context.Context, func(), error)) (context.Context, func(), error) {
	if busy() {
		return nil, nil, transcode.ErrTooManyTranscodes
	}
	job, release, err := slot(ctx)
	if err != nil {
		return nil, nil, err
	}
	job, cancel := cancelPreviewWhen(job, busy)
	return job, func() { cancel(); release() }, nil
}

func (a *App) previewInput(ctx context.Context, input string) (string, func(), error) {
	// The spike source offers an owned local file, not a remote range URL.
	if a.spikeLibrary != nil && filepath.IsAbs(input) {
		return input, func() {}, nil
	}
	return a.playback.PreviewInput(ctx, input)
}
