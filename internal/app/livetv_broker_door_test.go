package app

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/livetv"
)

// Lose the coordinator's renewal while leaving its worker and input running.
// A second server must restore a broker path, including its original grant.
func TestLiveBrokerChangesDoor(t *testing.T) {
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
	ch, err := a.livetv.SaveChannel(ctx, livetv.Channel{ID: homedOn("broker", a, b), Name: "Broker", Number: "2", Kind: "iptv", Enabled: true, StreamURL: up.URL + "/index.m3u8"})
	if err != nil {
		t.Fatal(err)
	}
	b.livetv.LineupWritten(ctx)
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	device := core.Device{ID: "screen"}
	req := frontend.PlanRequest{Protocol: "jellyfin", Channel: ch.ID, Viewer: viewer, Device: device, Caps: core.ClientCaps{ClientID: frontend.PlaybackClientID("jellyfin", device.ID)}}
	plan, err := a.frontends.broker.Plan(ctx, req)
	if err != nil {
		t.Fatal("plan", err)
	}
	pub, err := a.frontends.broker.Open(ctx, frontend.OpenRequest{Protocol: req.Protocol, Viewer: viewer, PlanID: plan.ID, Device: device})
	if err != nil {
		t.Fatal("open", err)
	}
	get := func(server *App, path string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
		// Disable ordinary forwarding back to the old broker.
		r.Header.Set(core.DeliveryHopHeader, "1")
		server.frontends.broker.ServeMediaFor(req.Protocol, w, r)
		if w.Code != want || want == 200 && !strings.Contains(w.Body.String(), "#EXTINF:") {
			t.Fatalf("broker got %d want %d: %.140s", w.Code, want, w.Body.String())
		}
	}
	get(a, pub.MediaPath, 200)
	original, err := a.playStore().Lookup(ctx, "live", pub.ID)
	if err != nil {
		t.Fatal(err)
	}
	a.draining.Store(true)
	a.cleanupLiveTVSession(original.ID)
	if !(sessionLive{app: a}).DetachLive(original.ID) {
		t.Fatal("shutdown would stop a transferable play")
	}
	a.playStore().Close()
	start := time.Now()
	get(b, strings.Replace(pub.MediaPath, "/live/", "-changed/live/", 1), 404)
	get(b, pub.MediaPath, 200)
	t.Logf("same broker grant and live worker recovered in %v", time.Since(start))
	rec, err := b.playStore().Lookup(ctx, "live", pub.ID)
	if err != nil || !b.playStore().Owns(rec) || rec.Epoch != 2 {
		t.Fatalf("broker did not take over the session: %v, epoch %d", err, rec.Epoch)
	}
	if len(a.livetv.ViewingSessions()) != 1 || len(b.livetv.ViewingSessions()) != 0 {
		t.Fatal("worker was replaced")
	}
	if err := b.frontends.broker.Stop(frontend.ByViewer(ctx), frontend.SessionAccess{Protocol: req.Protocol, Device: device, Viewer: viewer}, pub.ID); err != nil {
		t.Fatal(err)
	}
	get(b, pub.MediaPath, 404)
	a.draining.Store(false)
	until(t, "peer accepting live plays", func() bool { return b.playStore().Enabled() })
	// The frontend projection, like the grant, survives a playlist write.
	req.Protocol = "vela"
	// The next play is opened on the second server, on a channel it reads.
	theirs, err := b.livetv.SaveChannel(ctx, livetv.Channel{ID: homedOn("broker", b, a), Name: "Theirs", Number: "4", Kind: "iptv", Enabled: true, StreamURL: up.URL + "/index.m3u8"})
	if err != nil {
		t.Fatal(err)
	}
	a.livetv.LineupWritten(ctx)
	req.Channel = theirs.ID
	req.Caps.ClientID = frontend.PlaybackClientID(req.Protocol, device.ID)
	plan, err = b.frontends.broker.Plan(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	pub, err = b.frontends.broker.Open(ctx, frontend.OpenRequest{Protocol: req.Protocol, Viewer: viewer, PlanID: plan.ID, Device: device})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"channel":"broker"}`
	if err := b.frontends.broker.SaveLivePlan(ctx, pub.ID, []byte(want)); err != nil {
		t.Fatal(err)
	}
	get(b, pub.MediaPath, 200)
	grant, _, _ := strings.Cut(strings.TrimPrefix(pub.MediaPath, "/sessions/media/"+pub.ID+"/"), "/")
	for _, tc := range []struct {
		grant  string
		viewer int64
		device string
		ok     bool
	}{
		{grant, 0, "", true}, {grant + "x", 0, "", false}, {"", viewer.ID, device.ID, true}, {"", viewer.ID, "another", false}, {"", viewer.ID + 1, device.ID, false},
	} {
		raw, err := a.frontends.broker.LivePlan(ctx, pub.ID, tc.grant, tc.viewer, tc.device)
		if tc.ok && (err != nil || string(raw) != want) || !tc.ok && (err == nil || len(raw) != 0) {
			t.Fatalf("projection authorization: expected access %t, error %v", tc.ok, err)
		}
	}
	// SIGTERM releases the coordinator before closing its broker. Broker
	// shutdown must not turn that release into a user Stop.
	b.draining.Store(true)
	defer b.draining.Store(false)
	if _, err := b.playStore().Release(ctx); err != nil {
		t.Fatal(err)
	}
	b.frontends.broker.Close(ctx)
	released, err := a.playStore().Lookup(ctx, "live", pub.ID)
	if err != nil || released.Pending || !b.livetv.Running(released.ID) {
		t.Fatalf("graceful release retired the live source: pending %t error %v", released.Pending, err)
	}

}
