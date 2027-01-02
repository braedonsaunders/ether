package frontend

import (
	"context"
	"encoding/base64"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Live event model aliases so frontends exchange live event payloads without
// importing internal/core or internal/liveevents directly.
type LiveEvent = core.LiveEvent
type LiveEventDetail = core.LiveEventDetail
type LiveEventAlert = core.LiveEventAlert
type LiveEventEntity = core.LiveEventEntity
type LiveEventTable = core.LiveEventTable
type LiveEventWatchTarget = core.LiveEventWatchTarget

// LiveEventStreamRequest scopes a viewer's live stream. Plugin screens
// carry their own topics; the live-events part only delivers alerts.
type LiveEventStreamRequest struct {
	Alerts bool
}

// LiveEventStream delivers viewer-scoped in-app alerts until Close.
type LiveEventStream interface {
	// Alerts delivers alerts when Alerts was requested, or nil.
	Alerts() <-chan LiveEventAlert
	// Close unsubscribes from the hub.
	Close()
}

// LiveEvents exposes live event availability, alerts and the viewer's
// spoiler preference to mounted frontends. Nil on Host means live event
// feeds are not wired. Live event data reaches clients through plugin
// screens (docs/plugin-screens.md).
type LiveEvents interface {
	// Available reports whether at least one enabled plugin currently contributes
	// an active live event feed.
	Available(ctx context.Context) bool
	// Subscribe opens a viewer-scoped alert stream.
	Subscribe(ctx context.Context, viewer *Viewer, req LiveEventStreamRequest) (LiveEventStream, error)
	// SpoilerFree reads the viewer's spoilerFree preference (default false).
	SpoilerFree(ctx context.Context, viewer *Viewer) (bool, error)
}

// UpcomingEventsQuery selects the coming events of one Home row.
type UpcomingEventsQuery struct {
	Now time.Time
	// Days is how far ahead to look.
	Days int
	// Leagues are ids, short names or names. Empty is every league.
	Leagues []string
	// FavoritesOnly keeps events with a team or person the viewer follows.
	FavoritesOnly bool
	Limit         int
}

// LiveEventSchedule lists events that have not started. A LiveEvents host
// service may implement it.
type LiveEventSchedule interface {
	// UpcomingEvents returns stored events, soonest first, without waiting for
	// a plugin. pending reports that part of the schedule is still being read.
	UpcomingEvents(ctx context.Context, viewer *Viewer, q UpcomingEventsQuery) (events []LiveEvent, pending bool, err error)
	// UpcomingEvent returns one event the viewer may see.
	UpcomingEvent(ctx context.Context, viewer *Viewer, id string) (*LiveEvent, error)
	// StoredEvent is UpcomingEvent for Home, lists and pictures: it never waits for
	// a plugin. It is nil for an event that this server doesn't know. listed is false
	// for one that the schedule has listed and doesn't any more.
	StoredEvent(ctx context.Context, viewer *Viewer, id string) (event *LiveEvent, listed bool)
	// ScheduleRevision changes when the stored schedule does.
	ScheduleRevision() uint64
}

const upcomingEventPrefix = "event-"

// UpcomingEventKey is the item key of an event in apps that need one without
// separators. It is stable for as long as the plugin keeps the event's id.
func UpcomingEventKey(eventID string) string {
	return upcomingEventPrefix + base64.RawURLEncoding.EncodeToString([]byte(eventID))
}

// UpcomingEventID returns the event a key names.
func UpcomingEventID(key string) (string, bool) {
	payload, ok := strings.CutPrefix(key, upcomingEventPrefix)
	if !ok || len(payload) > 512 {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil || UpcomingEventKey(string(raw)) != key {
		return "", false
	}
	_, _, _, ok = core.ParseLiveEventID(string(raw))
	return string(raw), ok
}
