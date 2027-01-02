package plugins

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/events"
)

func (m *Manager) emitBusEvent(eventType, pluginID string, payload any, durable bool) {
	if m == nil {
		return
	}
	bus := m.flowsEventBus()
	if bus == nil {
		return
	}
	opts := []events.EnvelopeOption{
		events.WithSource("plugins"),
		events.WithCorrelation(events.Correlation{PluginID: pluginID}),
	}
	if durable {
		opts = append(opts, events.WithDurable())
	}
	if err := bus.PublishTyped(eventType, payload, opts...); err != nil && m.log != nil {
		m.log.Debug("plugins: emit bus event", "type", eventType, "plugin", pluginID, "err", err)
	}
}

func (m *Manager) pluginDisplayName(ctx context.Context, pluginID string) string {
	if m == nil || m.store == nil {
		return pluginID
	}
	if r, err := m.store.cachedRecord(ctx, pluginID); err == nil && r.Name != "" {
		return r.Name
	}
	return pluginID
}

func (m *Manager) markDegradedSinceLocked(pluginID string, at time.Time) {
	if m.degradedSince == nil {
		m.degradedSince = map[string]time.Time{}
	}
	if _, ok := m.degradedSince[pluginID]; !ok {
		m.degradedSince[pluginID] = at
	}
}

// rateLimitGrace is how long a plugin may keep asking for rate limit waits,
// with no successful call in between, before it is announced as degraded.
const rateLimitGrace = 5 * time.Minute

// quietWait reports whether a failure is a rate limit wait too short to
// announce, and keeps when the wait began in h.QuietSince. Only a wait that
// starts from good health is quiet, and any other failure ends the quiet.
func quietWait(h *Health, rateLimited, wasOK bool, now time.Time) bool {
	switch {
	case !rateLimited:
	case wasOK:
		h.QuietSince = now
		return true
	case !h.QuietSince.IsZero() && now.Sub(h.QuietSince) < rateLimitGrace:
		return true
	}
	h.QuietSince = time.Time{}
	return false
}

// degradeSlowLocked marks a plugin whose call was slow or timed out and
// reports whether that has to be announced: it was healthy, or its owner has
// not been told about the rate limit wait it is in.
func (m *Manager) degradeSlowLocked(pluginID string, h *Health) bool {
	since := m.now()
	switch {
	case h.Status == "ok":
		h.Status = "attention"
		h.Reason = "Recent calls were slow."
	case h.Status == "error" && !h.QuietSince.IsZero():
		since = h.QuietSince
	default:
		return false
	}
	h.QuietSince = time.Time{}
	m.markDegradedSinceLocked(pluginID, since)
	return true
}

func (m *Manager) clearDegradedSinceLocked(pluginID string, now time.Time) int64 {
	if m.degradedSince == nil {
		return 0
	}
	since, ok := m.degradedSince[pluginID]
	delete(m.degradedSince, pluginID)
	if !ok || since.IsZero() {
		return 0
	}
	return max(now.Sub(since).Milliseconds(), int64(0))
}
