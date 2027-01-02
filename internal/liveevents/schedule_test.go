package liveevents

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// waitSchedule asks until no day is missing and no read is running.
func waitSchedule(t *testing.T, hub *Hub, days int) []core.LiveEvent {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for time.Now().Before(deadline) {
		events, pending := hub.Schedule(context.Background(), days)
		hub.schedule.mu.Lock()
		running := len(hub.schedule.running) > 0
		hub.schedule.mu.Unlock()
		if !pending && !running {
			return events
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("schedule was not read")
	return nil
}

func scheduled(id, start, state string) core.LiveEvent {
	event := sampleEvent(id, state, "", "", "")
	event.Start = start
	return event
}

func TestScheduleReadsDaysInBackground(t *testing.T) {
	now := time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC)
	clk := newFakeClock(now)
	src := newFakePluginSource(FeedInfo{PluginID: "plug.a", FeedID: "scores", MinIntervalSec: 15})
	var mu sync.Mutex
	windows := map[string]string{}
	src.handler = func(_ context.Context, _ string, req plugins.Request) (plugins.Response, error) {
		from, to := req.Query["from"], req.Query["to"]
		mu.Lock()
		windows[from] = to
		mu.Unlock()
		var events []core.LiveEvent
		if from == "2026-12-24T00:00:00Z" {
			events = []core.LiveEvent{scheduled("next", "2026-12-25T01:00:00Z", "pre"), scheduled("done", "2026-12-24T01:00:00Z", "post"),
				scheduled("off", "2026-12-24T02:00:00Z", "postponed")}
		}
		body, err := json.Marshal(core.LiveEventsResponse{Events: events, NextPollSec: 15})
		return plugins.Response{Status: 200, Body: body}, err
	}
	hub := NewHub(Options{Source: src, Clock: clk})
	defer hub.Close()

	if events, pending := hub.Schedule(context.Background(), 2); len(events) != 0 || !pending {
		t.Fatalf("first read = %d events, pending %t; want nothing yet", len(events), pending)
	}
	events := waitSchedule(t, hub, 2)
	if len(events) != 1 || events[0].ID != "plug.a:scores:next" {
		t.Fatalf("events = %+v, want only the one that has not started", events)
	}
	mu.Lock()
	// Yesterday's date can hold tonight's games in the Americas.
	if len(windows) != 4 || windows["2026-12-21T00:00:00Z"] != "2026-12-21T23:59:59Z" || windows["2026-12-24T00:00:00Z"] == "" {
		t.Errorf("windows = %v, want one per day from yesterday", windows)
	}
	mu.Unlock()
	if hub.ScheduleRevision() == 0 {
		t.Error("revision did not change with the schedule")
	}
	if _, ok := hub.ScheduledEvent(context.Background(), "plug.a:scores:next"); !ok {
		t.Error("stored event was not found by id")
	}
	hub.mu.Lock()
	held := len(hub.events)
	hub.mu.Unlock()
	if held != 0 {
		t.Errorf("%d scheduled events took room in the live event cache", held)
	}

	// Fresh days are not read again; old ones are, while the row stays filled.
	calls, revision := src.calls.Load(), hub.ScheduleRevision()
	waitSchedule(t, hub, 2)
	if got := src.calls.Load(); got != calls {
		t.Errorf("fresh schedule made %d more calls", got-calls)
	}
	clk.Advance(scheduleRefreshAfter)
	if events, pending := hub.Schedule(context.Background(), 2); len(events) != 1 || pending {
		t.Errorf("stale schedule = %d events, pending %t; want it served", len(events), pending)
	}
	waitSchedule(t, hub, 2)
	if got := src.calls.Load(); got != calls+4 {
		t.Errorf("refresh made %d calls, want 4", got-calls)
	}
	if hub.ScheduleRevision() != revision {
		t.Error("an unchanged schedule changed its revision")
	}

	src.SetFeeds()
	hub.SyncFeeds(context.Background())
	if events, _ := hub.Schedule(context.Background(), 2); len(events) != 0 {
		t.Errorf("a disabled plugin left %d events", len(events))
	}
}

func TestScheduleFailureIsNotPendingForever(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC))
	src := newFakePluginSource(FeedInfo{PluginID: "plug.a", FeedID: "scores", MinIntervalSec: 15})
	src.handler = func(context.Context, string, plugins.Request) (plugins.Response, error) {
		return plugins.Response{}, errors.New("offline")
	}
	hub := NewHub(Options{Source: src, Clock: clk})
	defer hub.Close()
	waitSchedule(t, hub, 1)
	calls := src.calls.Load()
	waitSchedule(t, hub, 1)
	if got := src.calls.Load(); got != calls {
		t.Errorf("a failed read was repeated at once (%d more calls)", got-calls)
	}
	clk.Advance(scheduleRetryAfter)
	waitSchedule(t, hub, 1)
	if got := src.calls.Load(); got == calls {
		t.Error("a failed read was never tried again")
	}
}

func TestEventTitle(t *testing.T) {
	away, home := core.LiveEventCompetitor{Name: "Houston Texans", Short: "Texans"}, core.LiveEventCompetitor{Name: "Philadelphia Eagles", Short: "Eagles", Home: true}
	for want, event := range map[string]core.LiveEvent{
		"UFC 330":          {Title: "UFC 330"},
		"Texans at Eagles": {Competitors: []core.LiveEventCompetitor{home, away}},
		"Texans vs Paul":   {Competitors: []core.LiveEventCompetitor{away, {Name: "Paul"}}},
		"":                 {Competitors: []core.LiveEventCompetitor{away}},
	} {
		if got := EventTitle(event); got != want {
			t.Errorf("EventTitle = %q, want %q", got, want)
		}
	}
}

func TestSelectUpcoming(t *testing.T) {
	now := time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC)
	event := func(id, league, start, state string) core.LiveEvent {
		e := scheduled(id, start, state)
		e.ID, e.League = "plug.a:scores:"+id, core.LiveEventLeague{ID: league, Abbr: league, Name: league + " League"}
		return e
	}
	late, soon := event("late", "nfl", "2026-12-24T18:00:00Z", "pre"), event("soon", "ufc", "2026-12-22T14:00:00-05:00", "pre")
	late.Competitors[0].EntityID = "nfl-12"
	all := []core.LiveEvent{late, soon, soon,
		event("started", "nfl", "2026-12-22T17:59:00Z", "pre"), event("live", "nfl", "2026-12-22T18:30:00Z", "in"),
		event("far", "nfl", "2026-12-30T18:00:00Z", "pre"), event("undated", "nfl", "", "pre")}
	for _, tc := range []struct {
		name string
		edit func(*UpcomingFilter)
		want []string
	}{
		{"soonest first", func(*UpcomingFilter) {}, []string{"soon", "late"}},
		{"league in any case", func(f *UpcomingFilter) { f.Leagues = []string{"NFL"} }, []string{"late"}},
		{"league name", func(f *UpcomingFilter) { f.Leagues = []string{"ufc league"} }, []string{"soon"}},
		{"favourites", func(f *UpcomingFilter) { f.FavoritesOnly, f.Entities = true, []string{"plug.a:scores:team:nfl-12"} }, []string{"late"}},
		{"no favourites", func(f *UpcomingFilter) { f.FavoritesOnly = true }, nil},
		{"plugin not allowed", func(f *UpcomingFilter) { f.Allowed = func(string) bool { return false } }, nil},
		{"limit", func(f *UpcomingFilter) { f.Limit = 1 }, []string{"soon"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filter := UpcomingFilter{Now: now, Until: now.AddDate(0, 0, 7)}
			tc.edit(&filter)
			var got []string
			for _, e := range SelectUpcoming(all, filter) {
				_, _, id := ParseEventID(e.ID, "")
				got = append(got, id)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestScheduledEventID(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC))
	src := newFakePluginSource(FeedInfo{PluginID: "plug.a", FeedID: "scores", MinIntervalSec: 15})
	var started atomic.Bool
	src.handler = func(_ context.Context, _ string, req plugins.Request) (plugins.Response, error) {
		var events []core.LiveEvent
		if req.Query["from"] == "2026-12-24T00:00:00Z" {
			state := "pre"
			if started.Load() {
				state = "in"
			}
			events = append(events, scheduled("next", "2026-12-25T01:00:00Z", state))
		}
		body, err := json.Marshal(core.LiveEventsResponse{Events: events, NextPollSec: 15})
		return plugins.Response{Status: 200, Body: body}, err
	}
	hub := NewHub(Options{Source: src, Clock: clk})
	defer hub.Close()
	ctx, id := context.Background(), "plug.a:scores:next"
	key := core.EventKey(id)
	find := func() bool {
		got, ok := hub.ScheduledEventID(ctx, key)
		return ok && got == id
	}

	// Nothing has drawn the row here, so the first question starts the read.
	if find() {
		t.Fatal("event known before the schedule was read")
	}
	for deadline := time.Now().Add(time.Minute); !find(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("asking for an event did not read the schedule")
		}
	}

	waitSchedule(t, hub, 2)
	started.Store(true)
	clk.Advance(scheduleRefreshAfter)
	hub.Schedule(ctx, 2)
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Millisecond) {
		if _, listed := hub.ScheduledEvent(ctx, id); !listed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("started event stayed in the schedule")
		}
	}
	if !find() {
		t.Fatal("an open details page loses its event once it starts")
	}
	if event, listed, known := hub.KnownEvent(ctx, id); !known || listed || event.ID != id {
		t.Fatalf("a started event is known as %q, %t, listed %t", event.ID, known, listed)
	}
	if _, ok := hub.ScheduledEventID(ctx, core.EventKey("plug.a:scores:other")); ok {
		t.Fatal("unknown event found")
	}
}
