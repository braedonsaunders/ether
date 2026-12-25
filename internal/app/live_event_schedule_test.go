package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/liveevents"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

// startedEvents is a plugin whose events have all begun once it is told so. It counts
// the questions about single events; the schedule is read by days.
type startedEvents struct {
	liveevents.PluginSource
	begun  atomic.Bool
	single atomic.Int64
}

func (s *startedEvents) Call(ctx context.Context, plugin string, req plugins.Request) (plugins.Response, error) {
	if req.Query["ids"] != "" {
		s.single.Add(1)
	}
	if s.begun.Load() {
		return plugins.Response{Status: http.StatusOK, Body: json.RawMessage(`{"events":[],"nextPollSec":30}`)}, nil
	}
	return s.PluginSource.Call(ctx, plugin, req)
}

// laterClock is the real one, some time ahead.
type laterClock struct{ ahead atomic.Int64 }

func (c *laterClock) Now() time.Time { return time.Now().Add(time.Duration(c.ahead.Load())) }
func (c *laterClock) NewTimer(d time.Duration) liveevents.Timer {
	return laterTimer{time.NewTimer(d)}
}

type laterTimer struct{ *time.Timer }

func (t laterTimer) C() <-chan time.Time { return t.Timer.C }

func TestUpcomingEventsAccess(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	mgr, err := plugins.New(plugins.Deps{DB: db, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	mgr.RegisterRuntime("hosted", func(plugins.Installed) (plugins.Runtime, error) { return &fakeLiveEventsRuntime{}, nil })
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	const pluginID = "community.example.live"
	preview, err := mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio", Manifest: []byte(`{
		"id": "` + pluginID + `", "version": "1.0.0", "name": "Example Live", "description": "Generic live events plugin.",
		"ether": {"protocol": 1, "kind": "extension", "capabilities": ["live_events"], "summary": "$t:summary",
			"permissions": {"viewers": {"identity": "granted_viewers"}},
			"runtime": {"kind": "hosted", "entry": "plugin.js"}, "strings": {"en": "i18n/en.json"},
			"contributes": {"liveFeeds": [{"id": "main", "title": "$t:feed_title", "minIntervalSec": 15, "entityKinds": ["entrant"]}]}}}`),
		Files: map[string][]byte{"plugin.js": []byte(`export default function(){}`), "i18n/en.json": []byte(`{"summary":"Live updates","feed_title":"Main Feed"}`)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true}); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	source, clock := &startedEvents{PluginSource: liveevents.NewManagerSource(mgr)}, &laterClock{}
	hub := liveevents.NewHub(liveevents.Options{Source: source, DB: db, Clock: clock})
	defer hub.Close()
	a := &App{cfg: cfg, db: db, pluginsRT: &pluginRuntime{mgr: mgr}, liveEvents: hub}
	s := surfaceLiveEvents{app: a}

	query := frontend.UpcomingEventsQuery{Now: time.Date(2026, 11, 22, 18, 30, 0, 0, time.UTC), Days: 1, Limit: 24}
	owner := &core.User{ID: 1, IsOwner: true}
	var events []frontend.LiveEvent
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		var pending bool
		if events, pending, err = s.UpcomingEvents(ctx, owner, query); err != nil {
			t.Fatal(err)
		}
		if !pending {
			break
		}
	}
	const id = pluginID + ":main:ev-upcoming"
	if len(events) != 1 || events[0].ID != id {
		t.Fatalf("owner's events = %+v", events)
	}
	if event, err := s.UpcomingEvent(ctx, owner, id); err != nil || event.Title != "East vs West" {
		t.Fatalf("detail = %+v, %v", event, err)
	}
	// Following nothing leaves a favourites row empty, not unfiltered.
	favorites := query
	favorites.FavoritesOnly = true
	if events, _, err := s.UpcomingEvents(ctx, owner, favorites); err != nil || len(events) != 0 {
		t.Errorf("favourites with none saved = %d events, %v", len(events), err)
	}
	for name, viewer := range map[string]*core.User{
		"rating limit":        {ID: 1, IsOwner: true, MaxContentRating: "PG"},
		"no plugin grant":     {ID: 2},
		"nobody is signed in": nil,
	} {
		if events, _, err := s.UpcomingEvents(ctx, viewer, query); err != nil || len(events) != 0 {
			t.Errorf("%s: %d events, %v", name, len(events), err)
		}
		if _, err := s.UpcomingEvent(ctx, viewer, id); !errors.Is(err, frontend.ErrNotFound) {
			t.Errorf("%s: detail err = %v, want not found", name, err)
		}
	}

	// The event has begun, and the schedule lists it no more. A list, a favourite or a
	// picture on somebody's screen still has it, and none of them asks the plugin.
	source.begun.Store(true)
	clock.ahead.Store(int64(time.Hour))
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(5 * time.Millisecond) {
		hub.Schedule(ctx, 1)
		if _, listed := hub.ScheduledEvent(ctx, id); !listed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the event is still listed")
		}
	}
	key := core.EventKey(id)
	items, err := localPersonalAdapter{app: a}.ItemsMany(ctx, owner, []core.RatingKey{key})
	if err != nil || items[key].Title.Title != "East vs West" {
		t.Errorf("list = %+v, %v", items, err)
	}
	if title, err := a.sharedPersonalArtworkItem(ctx, owner, core.Device{}, key); err != nil || title.Event == nil {
		t.Errorf("picture of %+v, %v", title, err)
	}
	if event, listed := s.StoredEvent(ctx, owner, id); event == nil || listed {
		t.Errorf("stored event = %+v, listed %t", event, listed)
	}
	if asked := source.single.Load(); asked != 0 {
		t.Errorf("a list and a picture asked the plugin %d times", asked)
	}
}
