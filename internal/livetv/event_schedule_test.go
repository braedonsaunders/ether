package livetv

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestSchedulePreviewVisibilityAndUndo(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 29, 11, 0, 0, 0, time.UTC)
	clock := &testClock{now: now}
	s := testService(t, Options{Now: clock.Now})
	src := Source{ID: "bay", Name: "Bay", Playlist: m3uFixture("a=PPV 01: Otters @ Comets 13:00-15:00", "b=PPV 02: TBA", "c=UK| Willow HD")}
	if _, err := s.ImportSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Channels(ctx)
	if err != nil || len(rows) != 3 {
		t.Fatal(err, len(rows))
	}
	ids := map[string]string{}
	for _, c := range rows {
		ids[c.GuideID] = c.ID
	}
	g := OwnerGroup{ID: "shore", Name: "Shore", Channels: []string{ids["a"]}}
	if err := s.SaveOwnerGroups(ctx, []OwnerGroup{g}); err != nil {
		t.Fatal(err)
	}
	provider := tidyGroup{SourceID: src.ID, Group: rows[0].Group}
	d := tidyDraft{tidyPolicy: tidyPolicy{Schedule: []tidyGroup{provider}}}
	preview, err := s.tidyChannels(ctx, d, false)
	if err != nil || preview.Changed != 2 || len(preview.Rows) != 2 || preview.Rows[0].StartsAt+preview.Rows[1].StartsAt != now.Add(2*time.Hour).UnixMilli() {
		t.Fatal(err, preview)
	}
	check := func(n int) {
		t.Helper()
		cs, err := s.AllowedChannels(ctx, ownerUser())
		if err != nil || len(cs) != n {
			t.Fatal(now, len(cs), n, err)
		}
		for _, c := range cs {
			v, err := s.AllowedChannel(ctx, ownerUser(), c.ID)
			if err != nil || c.Name != v.Name {
				t.Fatal(c.Name, v.Name, err)
			}
		}
	}
	check(3)
	save := func(groups ...tidyGroup) {
		t.Helper()
		p, err := readTidyPolicy(ctx, s.o.DB)
		if err != nil {
			t.Fatal(err)
		}
		p.Schedule = groups
		if _, err := s.tidyChannels(ctx, tidyDraft{tidyPolicy: p}, true); err != nil {
			t.Fatal(err)
		}
	}
	save(provider)
	check(1)
	now = now.Add(2 * time.Hour)
	clock.Set(now)
	check(2)
	c, err := s.AllowedChannel(ctx, ownerUser(), ids["a"])
	if err != nil || c.Name != "Otters at Comets" {
		t.Fatal(c.Name, err)
	}
	ps, err := s.GuideForChannels(ctx, ownerUser(), now, now.Add(time.Hour), []string{c.ID})
	if err != nil || len(ps) != 1 || !ps[0].GuideGap || ps[0].Item.Title != c.Name {
		t.Fatal(err, ps)
	}
	if _, err := s.dvrFindProgramme(ctx, ownerUser(), ps[0].ID); err == nil {
		t.Fatal("gap accepted by DVR")
	}
	window, err := s.GuideWindowForChannels(ctx, ownerUser(), now, now.Add(time.Hour), []string{c.ID, ids["c"], ids["b"]})
	if err != nil || len(window.Channels) != 3 {
		t.Fatal(err)
	}
	for i, title := range []string{c.Name, "UK| Willow HD", ""} {
		ps := window.Channels[i].Programmes
		if title == "" {
			if len(ps) != 0 {
				t.Fatal("hidden slot", ps)
			}
			continue
		}
		if len(ps) != 1 || !ps[0].GuideGap || ps[0].Item.Title != title {
			t.Fatal(i, title, ps)
		}
	}
	h := newStagedChannel(t)
	h.s, h.c, h.now = s, c, now
	index := &stagedIndex{name: "main"}
	index.run((*broadcastPolicyTag)(nil), 0, now, 3, 1080)
	ss := h.viewer("x", h.rendition("main", 1080, index), fmp4Caps)
	if code, _ := get(func(w http.ResponseWriter, r *http.Request) { s.serveBroadcastPlaylist(w, r, ss) }); code != 200 {
		t.Fatal("initial list", code)
	}
	clock.Set(now.Add(2*time.Hour + 16*time.Minute))
	if code, _ := get(func(w http.ResponseWriter, r *http.Request) { s.serveBroadcastFMP4(w, r, ss, 1) }); code != 200 {
		t.Fatal("piece", code)
	}
	if code, _ := get(func(w http.ResponseWriter, r *http.Request) { s.serveBroadcastPlaylist(w, r, ss) }); code != 200 {
		t.Fatal("continued list", code)
	}
	now = now.Add(24 * time.Hour)
	clock.Set(now)
	src.Playlist = strings.ReplaceAll(src.Playlist, "Otters", "OTTERS")
	if _, err := s.ImportSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	check(1)
	raw, err := s.Channel(ctx, c.ID)
	if err != nil || !s.publishedTo(ctx, raw) {
		t.Fatal("playback boundary", err)
	}
	save(tidyGroup{OwnerGroupID: g.ID})
	check(2)
	save()
	check(3)
}

// An offline fixture declines every request so both paths must contact
// the provider again. A schedule must never short-circuit either tune.
func TestEventPresentationLeavesProviderRequestsAlone(t *testing.T) {
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusGone)
	}))
	defer server.Close()
	ctx := t.Context()
	s := testDVRViewerService(t, Options{HTTPClient: server.Client()})
	src := Source{ID: "arena", Name: "Arena", Playlist: "#EXTM3U\n#EXTINF:-1 tvg-id=\"ppv\" group-title=\"Arena\",PPV 01: TBA\n" + server.URL + "/stream.m3u8\n"}
	if _, err := s.ImportSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	cs, err := s.Channels(ctx)
	if err != nil || len(cs) != 1 {
		t.Fatal(err, len(cs))
	}
	id := cs[0].ID
	var baseline [2]int64
	for i := range 3 {
		if i != 0 {
			p, err := readTidyPolicy(ctx, s.o.DB)
			if err != nil {
				t.Fatal(err)
			}
			if i == 1 {
				p.Schedule = []tidyGroup{{SourceID: src.ID, Group: "Arena"}}
			} else {
				p.Schedule = nil
			}
			if _, err = s.tidyChannels(ctx, tidyDraft{tidyPolicy: p}, true); err != nil {
				t.Fatal(err)
			}
		}
		var counts [2]int64
		before := calls.Load()
		_, _ = s.Tune(ctx, ownerUser(), id, core.ClientCaps{})
		counts[0] = calls.Load() - before
		before = calls.Load()
		_, _ = s.recorder.tune(context.WithValue(ctx, dvrTuneKey{}, true), ownerUser(), id, dvrCaps, "record")
		counts[1] = calls.Load() - before
		if i == 0 {
			baseline = counts
		}
		if counts != baseline || counts[0] == 0 || counts[1] == 0 {
			t.Fatal(i, counts, baseline)
		}
	}
}

func TestHiddenSlotKeepsPlexAndRecording(t *testing.T) {
	ctx := core.WithLiveApp(t.Context(), "plex")
	now := time.Date(2026, 12, 29, 11, 0, 0, 0, time.UTC)
	s := testService(t, Options{Now: func() time.Time { return now }})
	u := ownerUser()
	src := Source{ID: "bay", Name: "Bay", Playlist: m3uFixture("a=PPV 01: TBA")}
	if _, err := s.ImportSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Channels(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatal(err)
	}
	c := rows[0]
	at := now.Add(5 * time.Hour)
	insertRatedCatchUpProgramme(t, s, c, "Winter final", "PG", at, time.Hour)
	guide := func(ctx context.Context) string {
		ps, err := s.Frontend().GuideForChannels(ctx, u, at, at.Add(time.Second), []string{c.ID})
		if err != nil {
			t.Fatal(err)
		}
		if len(ps) == 0 {
			return ""
		}
		return ps[0].ID
	}
	before := guide(ctx)
	if before == "" {
		t.Fatal("missing fixture")
	}
	if _, err := s.tidyChannels(ctx, tidyDraft{tidyPolicy: tidyPolicy{Schedule: []tidyGroup{{SourceID: src.ID, Group: c.Group}}}}, true); err != nil {
		t.Fatal(err)
	}
	if err := s.WaitForAppAvailability(ctx, u); err != nil {
		t.Fatal(err)
	}
	if visible, _ := s.AppAvailability(ctx, u); !visible {
		t.Fatal("hidden slot disabled Plex")
	}
	if cs, err := s.AllowedChannels(ctx, u); err != nil || len(cs) != 0 {
		t.Fatal("discovery", len(cs), err)
	}
	if _, err := s.Frontend().AllowedChannel(frontend.WithLiveTuneLookup(ctx), u, c.ID); err != nil {
		t.Fatal(err)
	}
	if guide(ctx) != "" || guide(frontend.WithProviderAirings(ctx)) != before {
		t.Fatal("saved recording lost its airing")
	}
}

// The owner's two times decide how long before its start and after its end a
// game's channel is listed, in the guide and in playlists for other apps.
func TestEventListingTimes(t *testing.T) {
	ctx := t.Context()
	day := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	clock := &testClock{now: day.Add(10 * time.Hour)}
	s := testService(t, Options{Now: clock.Now})
	src := Source{ID: "bay", Name: "Bay", Playlist: m3uFixture("a=PPV 01: Otters @ Comets 13:00-15:00")}
	if _, err := s.ImportSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Channels(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatal(err, len(rows))
	}
	save := func(lead, stay int) {
		t.Helper()
		p, err := readTidyPolicy(ctx, s.o.DB)
		if err != nil {
			t.Fatal(err)
		}
		p.Schedule, p.EventLead, p.EventStay = []tidyGroup{{SourceID: src.ID, Group: rows[0].Group}}, lead, stay
		if _, err := s.tidyChannels(ctx, tidyDraft{tidyPolicy: p}, true); err != nil {
			t.Fatal(err)
		}
	}
	listedAt := func(hours float64, app string, want bool) {
		t.Helper()
		clock.Set(day.Add(time.Duration(hours * float64(time.Hour))))
		cs, err := s.AllowedChannels(core.WithLiveApp(ctx, app), ownerUser())
		if err != nil || len(cs) == 1 != want {
			t.Fatalf("at %v in %q: %d channels, want listed=%v (%v)", hours, app, len(cs), want, err)
		}
	}
	save(0, 0) // one hour each
	listedAt(11.5, "", false)
	listedAt(12, "", true)
	for _, app := range []string{"", "m3u", "xtream"} {
		listedAt(15.75, app, true)
		listedAt(16.25, app, false)
	}
	save(180, 240)
	listedAt(10, "", true)
	listedAt(9.75, "", false)
	listedAt(18.75, "", true)
	listedAt(18.75, "m3u", true)
	listedAt(19.25, "m3u", false)
}
