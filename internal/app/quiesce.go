package app

import (
	"context"
	"time"
)

// quiesce waits, up to max, until the work the App does behind its
// responses is idle: catalogue refreshes and recounts behind reads, Plex
// Home screens rebuilt behind a response, viewer models rebuilt after a
// watch-state change (a debounced rebuild is started at once) and Xtream
// whole-library listings built behind a sign-in. The performance gate
// calls it before each measured request, so a request's work never depends
// on whether an earlier request's background work has finished. It reports
// whether everything went idle. Production never calls it.
func (a *App) quiesce(ctx context.Context, max time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, max)
	defer cancel()
	// Some frontend workers expose only a busy count. Resample those
	// counters until they drain. The catalogue and app groups can signal
	// their completions directly.
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	var generation uint64
	var idle bool
	for ctx.Err() == nil {
		if a.personalize != nil {
			a.personalize.FlushDebounced()
		}
		busy := 0
		var current uint64
		var catalogIdle <-chan struct{}
		if a.catalog != nil {
			current = a.catalog.WriteGeneration()
			catalogIdle = a.catalog.BackgroundIdle()
			busy += a.catalog.BackgroundBusy()
		}
		appIdle := a.background.Idle()
		if a.state != nil {
			busy += a.state.PendingWatchWrites()
		}
		if a.personalize != nil {
			busy += a.personalize.BackgroundBusy()
		}
		if a.availability != nil {
			busy += a.availability.GateSeedsRunning()
		}
		busy += a.frontends.backgroundBusy()
		if busy == 0 && catalogIdle == nil && appIdle == nil {
			// A completed writer may invalidate a page or wake another
			// worker. Require two idle observations in the same generation.
			if idle && current == generation &&
				(a.catalog == nil || a.catalog.WriteGeneration() == current && a.catalog.BackgroundIdle() == nil) &&
				a.background.Idle() == nil {
				return true
			}
			idle, generation = true, current
		} else {
			idle = false
		}
		select {
		case <-ctx.Done():
			return false
		case <-catalogIdle:
		case <-appIdle:
		case <-tick.C:
		}
	}
	return false
}
