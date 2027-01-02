package plex

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

type eventSchedule struct {
	frontend.LiveEvents
	events  []frontend.LiveEvent
	asked   frontend.UpcomingEventsQuery
	plugins int // reads that may wait for a plugin
}

func (e *eventSchedule) UpcomingEvents(_ context.Context, _ *frontend.Viewer, q frontend.UpcomingEventsQuery) ([]frontend.LiveEvent, bool, error) {
	e.asked = q
	return e.events[:min(q.Limit, len(e.events))], false, nil
}

func (e *eventSchedule) UpcomingEvent(ctx context.Context, viewer *frontend.Viewer, id string) (*frontend.LiveEvent, error) {
	e.plugins++
	if event, ok := e.StoredEvent(ctx, viewer, id); ok {
		return event, nil
	}
	return nil, frontend.ErrNotFound
}

func (e *eventSchedule) StoredEvent(_ context.Context, _ *frontend.Viewer, id string) (*frontend.LiveEvent, bool) {
	for i := range e.events {
		if e.events[i].ID == id {
			return &e.events[i], true
		}
	}
	return nil, false
}

func (*eventSchedule) ScheduleRevision() uint64 { return 1 }

type eventRowRecommender struct {
	*continueGateRecommender
	options map[string]string
	off     bool
}

func (r *eventRowRecommender) HomeRowOptions(_ context.Context, _ *core.User, _ core.HubContext, id string) (map[string]string, bool) {
	return r.options, id == frontend.UpcomingEvents && !r.off
}

type drawnPosters struct{ last frontend.TitlePoster }

func (d *drawnPosters) Title(_ context.Context, p frontend.TitlePoster) ([]byte, string, error) {
	d.last = p
	var out bytes.Buffer
	err := jpeg.Encode(&out, image.NewRGBA(image.Rect(0, 0, 240, 360)), nil)
	return out.Bytes(), "image/jpeg", err
}

type eventContainer struct {
	MediaContainer struct {
		Size     int
		Hub      []struct{ HubIdentifier, Key, Title string }
		Metadata []struct {
			RatingKey, Key, Type, Title, Tagline, Studio, Summary, Thumb, OriginallyAvailableAt string
			Media                                                                               []json.RawMessage
		}
	}
}

func eventFixture(t *testing.T) (*fixture, *eventSchedule, *eventRowRecommender) {
	t.Helper()
	f := newFixture()
	t.Cleanup(func() { _ = f.srv.Close() })
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.Local)
	f.srv.setTestNow(func() time.Time { return now })
	schedule := &eventSchedule{events: []frontend.LiveEvent{
		{ID: "org.ether.sports:sports:nfl-1", Title: "Chiefs at Bills", Start: now.Add(10*time.Hour + 30*time.Minute).UTC().Format(time.RFC3339),
			League: core.LiveEventLeague{ID: "nfl", Name: "National Football League", Abbr: "NFL"}, Venue: "Highmark Stadium",
			Broadcasts: []core.LiveEventBroadcast{{Name: "NBC"}, {Name: "NBC"}, {Name: "Peacock"}}},
		{ID: "org.ether.sports:sports:ufc-2", Title: "UFC 330", Start: now.Add(4 * 24 * time.Hour).UTC().Format(time.RFC3339),
			League: core.LiveEventLeague{ID: "ufc", Name: "UFC"}},
	}}
	f.srv.mutateHost(func(h *frontend.Host) { h.LiveEvents = schedule })
	rec := &eventRowRecommender{continueGateRecommender: &continueGateRecommender{fakeRecommender: &fakeRecommender{
		home: []core.Hub{{ID: "home.trending", Title: "Trending", Promoted: true, Items: []core.Title{alien}}}}}}
	f.srv.setRecommender(rec)
	return f, schedule, rec
}

func readEvents(t *testing.T, f *fixture, path string) eventContainer {
	t.Helper()
	rec := f.get(t, path, jsonAccept...)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s = %d %s", path, rec.Code, rec.Body.String())
	}
	var out eventContainer
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// The row shows without Live TV, which most owners of a sports plugin on Plex
// do not have, and opens a details page with nothing to play.
func TestUpcomingEventsOnHome(t *testing.T) {
	f, schedule, rec := eventFixture(t)
	rec.options = map[string]string{"days": "3", "leagues": " NFL ,, ufc", "favorites": "true"}
	for _, path := range []string{"/hubs", "/hubs/promoted"} {
		hubs := readEvents(t, f, path).MediaContainer.Hub
		if !slices.ContainsFunc(hubs, func(h struct{ HubIdentifier, Key, Title string }) bool {
			return strings.HasPrefix(h.HubIdentifier, frontend.UpcomingEvents) && h.Title == "Upcoming events" && h.Key == upcomingEventsPath
		}) {
			t.Errorf("%s has no Upcoming events row: %+v", path, hubs)
		}
	}
	if q := schedule.asked; q.Days != 3 || !q.FavoritesOnly || !slices.Equal(q.Leagues, []string{"NFL", "ufc"}) {
		t.Errorf("row options read as %+v", q)
	}

	cards := readEvents(t, f, upcomingEventsPath).MediaContainer.Metadata
	if len(cards) != 2 || cards[0].Title != "Today 7:30 PM · Chiefs at Bills" || cards[1].Title != "Saturday 9:00 AM · UFC 330" {
		t.Fatalf("cards = %+v", cards)
	}
	detail := readEvents(t, f, cards[0].Key).MediaContainer
	if detail.Size != 1 || len(detail.Metadata) != 1 {
		t.Fatalf("detail = %+v", detail)
	}
	md := detail.Metadata[0]
	if md.RatingKey != cards[0].RatingKey || md.Title != "Chiefs at Bills" || md.Studio != "National Football League" || md.OriginallyAvailableAt != "2026-12-22" || len(md.Media) != 0 {
		t.Errorf("detail = %+v", md)
	}
	for _, want := range []string{"Not available yet", "Today 7:30 PM", "Venue: Highmark Stadium", "On NBC, Peacock"} {
		if !strings.Contains(md.Summary, want) {
			t.Errorf("summary %q lacks %q", md.Summary, want)
		}
	}
	page := readEvents(t, f, upcomingEventsPath+"?X-Plex-Container-Start=1&X-Plex-Container-Size=1").MediaContainer.Metadata
	if len(page) != 1 || page[0].RatingKey != cards[1].RatingKey {
		t.Errorf("second page = %+v", page)
	}
}

func TestUpcomingEventsRowHidden(t *testing.T) {
	for name, edit := range map[string]func(*fixture, *eventSchedule, *eventRowRecommender){
		"not on Home":    func(_ *fixture, _ *eventSchedule, r *eventRowRecommender) { r.off = true },
		"nothing coming": func(_ *fixture, e *eventSchedule, _ *eventRowRecommender) { e.events = nil },
		"no event feeds": func(f *fixture, _ *eventSchedule, _ *eventRowRecommender) {
			f.srv.mutateHost(func(h *frontend.Host) { h.LiveEvents = nil })
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, schedule, rec := eventFixture(t)
			edit(f, schedule, rec)
			for _, hub := range readEvents(t, f, "/hubs").MediaContainer.Hub {
				if strings.HasPrefix(hub.HubIdentifier, frontend.UpcomingEvents) {
					t.Error("the row is on Home")
				}
			}
			if got := readEvents(t, f, upcomingEventsPath).MediaContainer.Metadata; len(got) != 0 {
				t.Errorf("listing has %d events", len(got))
			}
		})
	}
}

func TestUpcomingEventPosterAndBadKeys(t *testing.T) {
	f, schedule, _ := eventFixture(t)
	posters := &drawnPosters{}
	f.srv.setGeneratedPosters(posters)
	thumb := readEvents(t, f, upcomingEventsPath).MediaContainer.Metadata[0].Thumb
	for _, path := range []string{thumb, "/photo/:/transcode?width=240&height=360&url=" + url.QueryEscape(thumb)} {
		posters.last = frontend.TitlePoster{}
		if rec := f.get(t, path); rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/jpeg" {
			t.Errorf("%s = %d %s", path, rec.Code, rec.Header().Get("Content-Type"))
		}
		if p := posters.last; p.Title != "Chiefs at Bills" || p.Subtitle != "NFL · Dec 22 7:30 PM" {
			t.Errorf("%s drew %+v", path, p)
		}
	}
	if schedule.plugins != 0 {
		t.Errorf("the pictures asked a plugin %d times", schedule.plugins)
	}
	for _, key := range []string{"event-", "event-!!", frontend.UpcomingEventKey("no-namespace"), frontend.UpcomingEventKey("a:b:gone")} {
		if rec := f.get(t, "/library/metadata/"+key, jsonAccept...); rec.Code != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", key, rec.Code)
		}
	}
	// Apps ask for these around a details page, and some offer Play anyway.
	key := frontend.UpcomingEventKey("org.ether.sports:sports:nfl-1")
	for _, path := range []string{"/library/metadata/" + key + "/children", "/library/metadata/" + key + "/related", "/library/metadata/" + key + "/similar",
		"/video/:/transcode/universal/decision?path=" + url.QueryEscape("/library/metadata/"+key)} {
		if rec := f.get(t, path, jsonAccept...); rec.Code >= http.StatusInternalServerError {
			t.Errorf("%s = %d", path, rec.Code)
		}
	}
}

// A stored Home knows its events, so a viewer who may only see some libraries
// gets it at once like anybody else, without the events that started or went.
func TestStoredHomeChecksUpcomingEvents(t *testing.T) {
	f, schedule, _ := eventFixture(t)
	viewer := frontend.User{ID: 3, Username: "kid"}
	pr := &Request{User: &viewer}
	r := httptest.NewRequest(http.MethodGet, "/hubs", nil)
	r = r.WithContext(withRequest(r.Context(), pr))
	row := f.srv.upcomingEventsHub(r, 12)
	if row == nil || len(row.Metadata) != 2 {
		t.Fatalf("row = %+v", row)
	}
	f.srv.homePtr.Store(newHomeCache())
	mc := &model.MediaContainer{Hub: []model.Hub{*row}}
	e := &homeEntry{builtAt: time.Now(), shows: f.srv.collectHomeShows(r.Context(), &viewer, mc, nil, true)}
	if len(e.shows.unknown) != 0 || !e.shows.collected || len(e.shows.events) != 2 {
		t.Fatalf("shows = %+v", e.shows)
	}
	check := func(name string, want ...string) {
		t.Helper()
		cut, _, ok := f.srv.cutNow(r.Context(), pr, e, homeStamp{}, true, false)
		slices.Sort(cut.cards)
		slices.Sort(want)
		if !ok || !slices.Equal(cut.cards, want) {
			t.Errorf("%s: cut %v, %t, want %v", name, cut.cards, ok, want)
		}
	}
	first, second := row.Metadata[0].RatingKey, row.Metadata[1].RatingKey
	check("nothing changed")
	later := f.srv.now().Add(12 * time.Hour)
	f.srv.setTestNow(func() time.Time { return later })
	check("the first has started", first)
	schedule.events = schedule.events[:1]
	check("the second is gone too", first, second)
	if schedule.plugins != 0 {
		t.Errorf("a stored Home asked a plugin for %d events", schedule.plugins)
	}
}
