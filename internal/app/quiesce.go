package app

import (
	"context"
	"time"
)

// quiesce bounds the wait for callers that need to report a stalled worker.
func (a *App) quiesce(ctx context.Context, max time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, max)
	defer cancel()
	return a.waitForIdle(ctx) == nil
}

// waitForIdle drains finite startup and request work. Recheck all workers
// after each completion because a writer can wake a downstream worker.
func (a *App) waitForIdle(ctx context.Context) error {
	for ctx.Err() == nil {
		if a.personalize != nil {
			a.personalize.FlushDebounced()
		}
		generation := a.catalogGeneration()
		if signal := a.nextBackgroundCompletion(); signal != nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-signal:
			}
			continue
		}
		if a.catalogGeneration() == generation && a.nextBackgroundCompletion() == nil {
			return ctx.Err()
		}
	}
	return ctx.Err()
}

func (a *App) catalogGeneration() uint64 {
	if a.catalog == nil {
		return 0
	}
	return a.catalog.WriteGeneration()
}

func (a *App) nextBackgroundCompletion() <-chan struct{} {
	if signal := a.startupWork.Idle(); signal != nil {
		return signal
	}
	if signal := a.background.Idle(); signal != nil {
		return signal
	}
	if a.catalog != nil {
		if signal := a.catalog.BackgroundIdle(); signal != nil {
			return signal
		}
	}
	if a.state != nil {
		if signal := a.state.WatchWritesIdle(); signal != nil {
			return signal
		}
	}
	if a.personalize != nil {
		if signal := a.personalize.BackgroundIdle(); signal != nil {
			return signal
		}
	}
	if a.availability != nil {
		if signal := a.availability.GateSeedsIdle(); signal != nil {
			return signal
		}
	}
	if a.frontends != nil && a.frontends.registry != nil {
		for _, d := range a.frontends.registry.Descriptors() {
			inst, _ := a.frontends.registry.Instance(d.ID)
			if worker, ok := inst.(interface{ BackgroundSignals() []<-chan struct{} }); ok {
				for _, signal := range worker.BackgroundSignals() {
					if signal != nil {
						return signal
					}
				}
			}
		}
	}
	return nil
}
