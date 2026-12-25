package transcode

import (
	"context"
	"sync"
)

// Background analysis shares resources across all managers on the node.
// Viewer encoder reservations preempt it regardless of format or device.
var vaapiCalibration calibrationGate

// WaitForIdleAnalysis reserves the node's shared analysis slot. The returned
// context is canceled when a viewer reserves an encoder. Call finish after
// all analysis subprocesses have exited. It reports whether work was preempted
// or canceled (false). A canceled caller gets no reservation.
func WaitForIdleAnalysis(ctx context.Context) (run context.Context, finish func() bool) {
	return vaapiCalibration.waitIdle(ctx)
}

type calibrationGate struct {
	mu           sync.Mutex
	changed      chan struct{}
	active       int
	cancel       context.CancelFunc
	drained      chan struct{}
	waitForDrain bool
}

func (g *calibrationGate) notifyLocked() {
	if g.changed != nil {
		close(g.changed)
		g.changed = nil
	}
}

func (g *calibrationGate) beginEncode() func() {
	g.mu.Lock()
	g.active++
	drained := g.drained
	waitForDrain := g.waitForDrain
	if g.cancel != nil {
		g.cancel()
	}
	g.mu.Unlock()
	// Existing exclusive analysis can require the subprocess to finish
	// draining. Capability checks always let the viewer go first.
	if drained != nil && waitForDrain {
		<-drained
	}
	return func() {
		g.mu.Lock()
		g.active--
		g.notifyLocked()
		g.mu.Unlock()
	}
}

// measuring reports whether an analysis has the node to itself.
func (g *calibrationGate) measuring() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.drained != nil
}

func (g *calibrationGate) waitIdle(ctx context.Context) (context.Context, func() bool) {
	return g.waitIdleFor(ctx, true)
}

// A playback admission cancels capability checks immediately and can start
// its own work while the canceled child is being reaped. Such a check cannot
// publish a measurement after preemption.
func (g *calibrationGate) waitIdleFor(ctx context.Context, waitForDrain bool) (context.Context, func() bool) {
	g.mu.Lock()
	for ctx.Err() == nil {
		if g.active == 0 && g.drained == nil {
			run, cancel := context.WithCancel(ctx)
			g.cancel, g.drained = cancel, make(chan struct{})
			g.waitForDrain = waitForDrain
			g.mu.Unlock()
			return run, func() bool {
				g.mu.Lock()
				completed := run.Err() == nil
				cancel()
				close(g.drained)
				g.cancel, g.drained = nil, nil
				g.notifyLocked()
				g.mu.Unlock()
				return completed
			}
		}
		if g.changed == nil {
			g.changed = make(chan struct{})
		}
		changed := g.changed
		g.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-changed:
		}
		g.mu.Lock()
	}
	g.mu.Unlock()
	return nil, nil
}
