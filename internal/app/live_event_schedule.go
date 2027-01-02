package app

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/liveevents"
)

var _ frontend.LiveEventSchedule = surfaceLiveEvents{}

// upcomingEventWait bounds a details page's read of an event the stored
// schedule no longer holds.
const upcomingEventWait = 5 * time.Second

// upcomingEventsAllowed keeps events from viewers with a rating limit. Feeds
// carry no content rating, so nothing says a fight card suits a child.
func upcomingEventsAllowed(viewer *core.User) bool {
	return viewer != nil && viewer.MaxContentRating == ""
}

func (s surfaceLiveEvents) UpcomingEvents(ctx context.Context, viewer *frontend.Viewer, q frontend.UpcomingEventsQuery) ([]frontend.LiveEvent, bool, error) {
	hub := s.hub()
	if hub == nil || !upcomingEventsAllowed(viewer) {
		return nil, false, nil
	}
	var favorites []string
	if q.FavoritesOnly {
		var err error
		favorites, err = appFavoriteEntities(s).ListEntityKeys(ctx, viewer)
		if err != nil {
			return nil, false, err
		}
		if len(favorites) == 0 {
			return nil, false, nil
		}
	}
	days := min(max(q.Days, 1), liveevents.MaxScheduleDays)
	events, pending := hub.Schedule(ctx, days)
	allowed := map[string]bool{}
	events = liveevents.SelectUpcoming(events, liveevents.UpcomingFilter{
		Now: q.Now, Until: q.Now.AddDate(0, 0, days), Leagues: q.Leagues,
		FavoritesOnly: q.FavoritesOnly, Entities: favorites, Limit: q.Limit,
		Allowed: func(pluginID string) bool {
			ok, seen := allowed[pluginID]
			if !seen {
				ok = s.app.liveEventPluginAllowed(ctx, viewer, pluginID)
				allowed[pluginID] = ok
			}
			return ok
		},
	})
	return titledEvents(hub.ApplySpoilers(ctx, viewer, events)), pending, nil
}

func (s surfaceLiveEvents) UpcomingEvent(ctx context.Context, viewer *frontend.Viewer, id string) (*frontend.LiveEvent, error) {
	if event, _ := s.StoredEvent(ctx, viewer, id); event != nil {
		return event, nil
	}
	hub := s.hub()
	if hub == nil || !s.upcomingEventAllowed(ctx, viewer, id) {
		return nil, frontend.ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, upcomingEventWait)
	defer cancel()
	events, err := hub.GetEvents(ctx, viewer, []string{id})
	if err != nil {
		return nil, mapLiveEventError(err)
	}
	if len(events) == 0 {
		return nil, frontend.ErrNotFound
	}
	return &titledEvents(events)[0], nil
}

func (s surfaceLiveEvents) StoredEvent(ctx context.Context, viewer *frontend.Viewer, id string) (*frontend.LiveEvent, bool) {
	hub := s.hub()
	event, listed, known := hub.KnownEvent(ctx, id)
	if !known || !s.upcomingEventAllowed(ctx, viewer, id) {
		return nil, false
	}
	return &titledEvents(hub.ApplySpoilers(ctx, viewer, []core.LiveEvent{event}))[0], listed
}

func (s surfaceLiveEvents) upcomingEventAllowed(ctx context.Context, viewer *frontend.Viewer, id string) bool {
	return upcomingEventsAllowed(viewer) && s.app.liveEventPluginAllowed(ctx, viewer, liveEventIDPlugin(id))
}

func titledEvents(events []core.LiveEvent) []core.LiveEvent {
	for i := range events {
		events[i].Title = liveevents.EventTitle(events[i])
	}
	return events
}

func (s surfaceLiveEvents) ScheduleRevision() uint64 { return s.hub().ScheduleRevision() }
