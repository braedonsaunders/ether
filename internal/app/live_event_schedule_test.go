package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/liveevents"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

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
	hub := liveevents.NewHub(liveevents.Options{Source: liveevents.NewManagerSource(mgr), DB: db})
	defer hub.Close()
	s := surfaceLiveEvents{app: &App{db: db, pluginsRT: &pluginRuntime{mgr: mgr}, liveEvents: hub}}

	query := frontend.UpcomingEventsQuery{Now: time.Date(2026, 11, 22, 18, 30, 0, 0, time.UTC), Days: 1, Limit: 24}
	owner := &core.User{ID: 1, IsOwner: true}
	var events []frontend.LiveEvent
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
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
}
