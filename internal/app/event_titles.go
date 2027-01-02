package app

import (
	"context"
	"fmt"
	"hash/fnv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

// Plex draws the Upcoming events row itself. The other apps build Home from
// shared rows of titles and open, draw and list every item by its number, so
// for them an event is an unplayable title under core.EventKey.

const upcomingEventsRowLimit = 24

// upcomingEventsRowApps are the apps the shared row is built for.
func upcomingEventsRowApps(protocol core.Protocol) bool {
	switch protocol {
	case "jellyfin", "emby", "vela", "silo":
		return true
	}
	return false
}

func (a *App) eventsNow() time.Time {
	if now := a.fixtureClock(); now != nil {
		return now().Local()
	}
	return time.Now().Local()
}

func (a *App) upcomingEvents(ctx context.Context, viewer *core.User, hc core.HubContext, limit int) ([]frontend.LiveEvent, bool, error) {
	if a.liveEvents == nil || a.personalize == nil || viewer == nil {
		return nil, false, nil
	}
	options, ok := a.personalize.HomeRowOptions(ctx, viewer, hc, core.UpcomingEvents)
	if !ok {
		return nil, false, nil
	}
	return surfaceLiveEvents{app: a}.UpcomingEvents(ctx, viewer, frontend.NewUpcomingEventsQuery(options, a.eventsNow(), limit))
}

// upcomingEventsRow is the shared Home row, or nil when Home does not have it
// or nothing is coming up.
func (a *App) upcomingEventsRow(ctx context.Context, req frontend.RowRequest) *frontend.Row {
	if req.Placement != frontend.PlacementHome || req.Purpose != "" && req.Purpose != frontend.RowEvents || !upcomingEventsRowApps(core.Protocol(core.LiveApp(ctx))) {
		return nil
	}
	limit := upcomingEventsRowLimit
	if req.Limit > 0 {
		limit = min(limit, req.Limit)
	}
	events, pending, err := a.upcomingEvents(ctx, req.Viewer, candidateHubContext(situationFor(req)), limit)
	if err != nil {
		// An optional row must not cost the viewer the rest of Home.
		a.log.Warn("upcoming events row unavailable", "err", err)
		return nil
	}
	if pending {
		core.ReportHomeWorkPending(ctx)
	}
	if len(events) == 0 {
		return nil
	}
	const title = "Upcoming events"
	row := &frontend.Row{ID: core.UpcomingEvents, Kind: core.UpcomingEvents, Title: title, TitleMessage: rowtext.Label(title), Purpose: frontend.RowEvents}
	for _, event := range events {
		row.Entries = append(row.Entries, frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: a.titleOfEvent(ctx, event, req.Device.Language)})
	}
	return row
}

// upcomingEventsRevision changes when the row would, including when its first
// event starts and when "Tomorrow" becomes "Today".
func (a *App) upcomingEventsRevision(ctx context.Context, viewer *core.User, protocol core.Protocol) string {
	if !upcomingEventsRowApps(protocol) {
		return ""
	}
	events, pending, err := a.upcomingEvents(core.WithLiveApp(ctx, string(protocol)), viewer, core.HubContext{}, upcomingEventsRowLimit)
	if err != nil || len(events) == 0 && !pending {
		return ""
	}
	h := fnv.New64a()
	_, _ = fmt.Fprint(h, a.eventsNow().Format(time.DateOnly), pending)
	for _, event := range events {
		_, _ = fmt.Fprint(h, "\x00", event.ID, "\x00", event.Start, "\x00", event.Title, "\x00", event.Venue, event.Broadcasts)
	}
	return fmt.Sprintf(".events-%x", h.Sum64())
}

func (a *App) titleOfEvent(ctx context.Context, event frontend.LiveEvent, language string) *core.Title {
	now := a.eventsNow()
	text := frontend.DescribeEvent(event, now.In(frontend.ViewerZone(ctx)), language)
	title := &core.Title{
		Key: core.EventKey(event.ID), Type: core.TypeMovie, Title: text.Title, Tagline: text.When, Summary: text.Summary,
		Released: text.Start,
		// An image request carries no language, and an image address stands for
		// one picture, so every client gets the server's.
		Event: &core.TitleEvent{League: event.League.ID, LeagueName: event.League.Name, Short: text.Short, Kind: text.Kind, About: text.About,
			Label: frontend.DescribeEvent(event, now, a.cfg.Read().Catalog.Language).PosterLabel},
	}
	if !text.Start.IsZero() {
		title.Year = text.Start.Year()
		title.Event.StartsAt = text.Start.UTC().Format(time.RFC3339)
	}
	if event.League.Name != "" {
		title.Studios = []string{event.League.Name}
	}
	return title
}

// eventTitle is one event the viewer may see. It asks no plugin: lists ask for each of
// their titles and pictures here, and somebody waits for them.
func (a *App) eventTitle(ctx context.Context, viewer *core.User, key core.RatingKey) (*core.Title, error) {
	id, ok := a.liveEvents.ScheduledEventID(ctx, key)
	if !ok {
		return nil, core.ErrNotFound
	}
	event, _ := surfaceLiveEvents{app: a}.StoredEvent(ctx, viewer, id)
	if event == nil {
		return nil, core.ErrNotFound
	}
	return a.titleOfEvent(ctx, *event, experience.ItemLanguage(ctx)), nil
}

// storedEventTitle reads the schedule without a viewer, for callers that have
// already checked access.
func (a *App) storedEventTitle(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	id, ok := a.liveEvents.ScheduledEventID(ctx, key)
	if !ok {
		return nil, core.ErrNotFound
	}
	event, _, known := a.liveEvents.KnownEvent(ctx, id)
	if !known {
		return nil, core.ErrNotFound
	}
	return a.titleOfEvent(ctx, titledEvents([]core.LiveEvent{event})[0], experience.ItemLanguage(ctx)), nil
}

func (a *App) eventTitleAllowed(ctx context.Context, viewer *core.User, key core.RatingKey) bool {
	id, ok := a.liveEvents.ScheduledEventID(ctx, key)
	return ok && upcomingEventsAllowed(viewer) && a.liveEventPluginAllowed(ctx, viewer, liveEventIDPlugin(id))
}
