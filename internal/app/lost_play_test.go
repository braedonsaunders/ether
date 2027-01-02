package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	plextimeline "github.com/braedonsaunders/ether/internal/frontend/kit/plextimeline"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/playback"
)

// A server that lost a play to another one ends it nowhere but at home: not
// when its app goes quiet, its janitor reports, or its own timers run out.
// The viewer's Stop there still ends it.
func TestLostChannelIsNeverEndedByItsOldServer(t *testing.T) {
	pair := newServerPair(t)
	ctx := t.Context()
	a, b := pair.apps[0], pair.apps[1]
	for _, server := range pair.apps {
		defer server.startLiveTVPlacement(ctx)()
	}
	until(t, "live placement", func() bool { return a.liveTVWorkAllowed() && b.liveTVWorkAllowed() && a.playStore().Enabled() })
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".ts") {
			fmt.Fprint(w, "same piece")
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\n/a.ts\n#EXTINF:4,\n/b.ts\n")
	}))
	defer up.Close()
	ch, err := a.livetv.SaveChannel(ctx, livetv.Channel{ID: homedOn("lost", a, b), Name: "Lost", Number: "3", Kind: "iptv", Enabled: true, StreamURL: up.URL + "/index.m3u8"})
	if err != nil {
		t.Fatal(err)
	}
	b.livetv.LineupWritten(ctx)
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	device := core.Device{ID: "screen"}
	req := frontend.PlanRequest{Protocol: "vela", Channel: ch.ID, Viewer: viewer, Device: device, Caps: core.ClientCaps{ClientID: frontend.PlaybackClientID("vela", device.ID)}}
	plan, err := a.frontends.broker.Plan(ctx, req)
	if err != nil {
		t.Fatal("plan", err)
	}
	pub, err := a.frontends.broker.Open(ctx, frontend.OpenRequest{Protocol: req.Protocol, Viewer: viewer, PlanID: plan.ID, Device: device})
	if err != nil {
		t.Fatal("open", err)
	}
	get := func(server *App, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, pub.MediaPath, nil)
		r.Header.Set(core.DeliveryHopHeader, "1")
		server.frontends.broker.ServeMediaFor(req.Protocol, w, r)
		if w.Code != want {
			t.Fatalf("broker got %d want %d: %.140s", w.Code, want, w.Body.String())
		}
	}
	get(a, 200)
	original, err := a.playStore().Lookup(ctx, "live", pub.ID)
	if err != nil {
		t.Fatal(err)
	}
	// A renews nothing more and lives on, as a server cut off for a while does.
	a.playStore().Close()
	until(t, "lease run out", func() bool {
		p, err := b.playStore().Lookup(ctx, "live", pub.ID)
		return err == nil && !p.Pending
	})
	get(b, 200)
	stands := func(after string) {
		t.Helper()
		p, err := b.playStore().Lookup(ctx, "live", pub.ID)
		if err != nil || !b.playStore().Owns(p) {
			t.Fatalf("%s on the old server ended the new one's channel: %v", after, err)
		}
		get(b, 200)
	}
	access := frontend.SessionAccess{Protocol: req.Protocol, Device: device, Viewer: viewer}
	if err := a.frontends.broker.Stop(frontend.AppQuiet(context.Background()), access, pub.ID); !errors.Is(err, frontend.ErrPlayMoved) {
		t.Fatalf("quiet app: %v", err)
	}
	stands("a quiet app")
	if err := (sessionLive{app: a, service: a.livetv}).Stop(context.Background(), &core.User{ID: viewer.ID}, original.ID); err != nil && !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
	stands("a stop with no mark")
	if p, _ := a.routedPlay(original.ID); p != nil {
		a.expireTune(p)
	}
	stands("the tune's timer")
	// The notice that a worker ended is for one that no longer runs; this one does.
	a.cleanupLiveTVSession(original.ID)
	stands("the worker's expiry")
	until(t, "old server drops it", func() bool { return len(a.frontends.broker.PlaybackSessions(pub.ID)) == 0 })
	stands("dropping it")

	if err := a.frontends.broker.Stop(frontend.ByViewer(ctx), access, pub.ID); err != nil {
		t.Fatal(err)
	}
	until(t, "viewer's Stop ends it", func() bool {
		_, err := b.playStore().Lookup(ctx, "live", pub.ID)
		return errors.Is(err, core.ErrNotFound)
	})
}

// The old server's Plex janitor still has the position from before the move.
// These are the two calls it makes.
func TestLostPlexFilmKeepsItsPosition(t *testing.T) {
	pair := newServerPair(t)
	ctx := t.Context()
	a, b := pair.apps[0], pair.apps[1]
	a.state.SetResumeAfter(1)
	b.state.SetResumeAfter(1)
	plextimeline.SetResumeAfter(1)
	t.Cleanup(func() { plextimeline.SetResumeAfter(0) })
	until(t, "capable peer", func() bool { _, _ = a.cluster.Nodes(ctx); return a.plays.Enabled() })
	urls := pair.urls
	pair.urls = [2]string{urls[0], urls[0]}
	app := &balancedApp{t: t, pair: pair}
	id, _, playlist, _ := plexDoorPlay(app, true)
	_, segments := doorHLS(app, playlist)
	app.call("GET", segments[0], "")
	key := pair.title.Key
	timeline := func(ms int) {
		app.call("GET", fmt.Sprintf("/:/timeline?ratingKey=%s&key=/library/metadata/%s&time=%d&duration=65000&session=%s&state=playing", key, key, ms, id), "")
	}
	timeline(10000)
	// Nothing may announce or record an end of the film at the old server.
	var stops, loud atomic.Int32
	defer a.playback.Subscribe(func(ev playback.Event) {
		if ev.Kind == "stop" {
			stops.Add(1)
			if !ev.Moved {
				loud.Add(1)
			}
		}
	})()
	own, err := a.playStore().Lookup(ctx, "plex", id)
	if err != nil {
		t.Fatal(err)
	}
	a.playStore().Close()
	until(t, "lease run out", func() bool {
		p, err := b.playStore().Lookup(ctx, "plex", id)
		return err == nil && !p.Pending
	})
	pair.urls = [2]string{urls[1], urls[1]}
	app.call("GET", segments[1], "")
	timeline(30000)
	viewer, err := b.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	position := func() time.Duration {
		t.Helper()
		for _, server := range pair.apps {
			if err := server.state.Flush(ctx); err != nil {
				t.Fatal(err)
			}
		}
		status, err := b.state.Get(ctx, viewer.ID, key)
		if err != nil {
			t.Fatal(err)
		}
		return status.ViewOffset
	}
	before := position()
	if before == 0 {
		t.Fatal("no position to keep")
	}
	access := frontend.SessionAccess{Viewer: viewer, Protocol: "plex", Device: core.Device{ID: "tv"}, Item: key}
	stale := frontend.Timeline{PlaybackID: "player", State: "stopped", Position: 5 * time.Second, Duration: 65 * time.Second}
	janitor := func() {
		t.Helper()
		if err := a.frontends.broker.Report(context.Background(), access, id, stale); !errors.Is(err, frontend.ErrPlayMoved) {
			t.Fatalf("janitor's report: %v", err)
		}
		if err := a.frontends.broker.ReportProgress(context.Background(), access, key, stale); !errors.Is(err, frontend.ErrPlayMoved) {
			t.Fatalf("janitor's report without a session: %v", err)
		}
		p, err := b.playStore().Lookup(ctx, "plex", id)
		if err != nil || !b.playStore().Owns(p) {
			t.Fatalf("janitor ended the new server's film: %v", err)
		}
		if got := position(); got != before {
			t.Fatalf("janitor moved the position from %v to %v", before, got)
		}
	}
	janitor()
	// A's renewals are stopped, so only a question about the film tells it of
	// the loss. A server whose renewals run hears of it from the next one.
	if a.playStore().Readable(ctx, own) {
		t.Fatal("the old server may still read the film it lost")
	}
	until(t, "old server drops it", func() bool { _, ok := a.frontends.broker.PlexSessionSource(id); return !ok })
	janitor()
	until(t, "old server releases its source", func() bool { return stops.Load() > 0 })
	if loud.Load() != 0 {
		t.Fatal("the old server announced the end of a film that plays on")
	}
}
