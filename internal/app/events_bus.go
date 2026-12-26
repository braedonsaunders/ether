package app

import (
	"cmp"
	"log/slog"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
)

func (a *App) initEventBus() {
	if a == nil || a.eventBus != nil {
		return
	}
	a.eventRegistry = events.NewBuiltinRegistry()

	var nodeID string
	if a.cluster != nil {
		nodeID = a.cluster.Self().ID
	}

	var dropMu sync.Mutex
	dropsBySub := make(map[string]uint64)

	var logger *slog.Logger
	if a.log != nil {
		logger = a.log.With("component", "events")
	}

	a.eventBus = events.NewBus(events.BusOptions{
		NodeID:             nodeID,
		VideoConversionOff: a.videoConversionOffReason,
		Registry:           a.eventRegistry,
		Logger:             logger,
		OnDrop: func(subscriber string, ev events.Envelope) {
			if ev.Type == "flows.bus.dropped" {
				return
			}
			dropMu.Lock()
			if len(dropsBySub) >= 512 {
				if _, exists := dropsBySub[subscriber]; !exists {
					dropMu.Unlock()
					return
				}
			}
			dropsBySub[subscriber]++
			dropped := dropsBySub[subscriber]
			dropMu.Unlock()

			if dropped != 1 && dropped%100 != 0 {
				return
			}
			capacity := 0
			if bus := a.eventBus; bus != nil {
				for _, st := range bus.Stats().Subscribers {
					if st.Name == subscriber {
						capacity = st.Capacity
						break
					}
				}
			}
			a.publishEvent("flows.bus.dropped", map[string]any{
				"subscriber":   subscriber,
				"eventType":    ev.Type,
				"droppedTotal": dropped,
				"capacity":     capacity,
			}, events.WithSource("events.bus"))
		},
	})
	a.closers = append(a.closers, a.eventBus.Close)
}

// videoConversionOffReason says which switch keeps this server from converting video
// for viewer, or that it has no converter that works. Empty: nothing does.
func (a *App) videoConversionOffReason(viewer *core.User) string {
	if a.cfg == nil {
		return ""
	}
	cfg := a.cfg.Read().Transcode
	switch {
	case cfg.VideoTranscodingOff() || cfg.VideoEncodeBlocked():
		return "this device needs video conversion, which is turned off on this server"
	case a.safety != nil && a.safety.VideoTranscodingDisabled(viewer):
		return "this device needs video conversion, which is turned off for " + cmp.Or(viewer.Title, viewer.Username, "this viewer")
	}
	tc, ok := a.activeTranscoder().(interface{ VideoTranscodingOff() bool })
	if a.activeTranscoder() != nil && (!ok || !tc.VideoTranscodingOff()) {
		return ""
	}
	where := "this server"
	if a.cluster != nil {
		where = "the server " + cmp.Or(a.cluster.Self().Name, a.cluster.Self().ID)
	}
	return "this device needs video conversion, and " + where + " has no working converter"
}

// EventBus returns the process-wide structured event bus.
func (a *App) EventBus() *events.Bus {
	if a == nil {
		return nil
	}
	return a.eventBus
}

// EventRegistry returns the schema registry backing EventBus.
func (a *App) EventRegistry() *events.Registry {
	if a == nil {
		return nil
	}
	return a.eventRegistry
}

// publishEvent publishes a typed event payload onto a.eventBus without ever
// blocking the caller. It is safe to call when a or a.eventBus is nil.
func (a *App) publishEvent(eventType string, payload any, opts ...events.EnvelopeOption) {
	if a == nil || a.eventBus == nil {
		return
	}
	if err := a.eventBus.PublishTyped(eventType, payload, opts...); err != nil && a.log != nil {
		a.log.Debug("events: publish failed", "type", eventType, "err", err)
	}
}
