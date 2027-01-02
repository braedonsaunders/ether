package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterplayback/playstate"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/livetv"
)

// No video card is involved. A channel opened on the first server must
// be addressable and stoppable through the second server too.
func TestLiveChannelAcrossDoors(t *testing.T) {
	pair := newServerPair(t)
	ctx := t.Context()
	a, b := pair.apps[0], pair.apps[1]
	for _, server := range pair.apps {
		defer server.startLiveTVPlacement(ctx)()
	}
	for deadline := time.Now().Add(20 * time.Second); !a.liveTVWorkAllowed() || !b.liveTVWorkAllowed(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("live placement did not start")
		}
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".ts") {
			fmt.Fprint(w, "channel piece")
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:17\n#EXTINF:4,\n/a.ts\n#EXTINF:4,\n/b.ts\n")
	}))
	defer up.Close()
	ch, err := a.livetv.SaveChannel(ctx, livetv.Channel{ID: homedOn("across", a, b), Name: "Across", Number: "1", Kind: "iptv", Enabled: true, StreamURL: up.URL + "/index.m3u8"})
	if err != nil {
		t.Fatal(err)
	}
	b.livetv.LineupWritten(ctx)
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	first, second := surfaceLiveTV{app: a, surface: "plex"}, surfaceLiveTV{app: b, surface: "plex"}
	info, err := first.TuneWithSession(ctx, viewer, ch.ID, core.ClientCaps{ClientID: "screen"}, "tv")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Stop(ctx, info.ID, viewer)
	read := func(s surfaceLiveTV, want int) string {
		t.Helper()
		w := httptest.NewRecorder()
		s.ServePlaylist(w, httptest.NewRequestWithContext(ctx, "GET", "/live/index.m3u8", nil), info.ID, viewer)
		if w.Code != want || want == 200 && !strings.Contains(w.Body.String(), "#EXTINF:") {
			t.Fatalf("playlist on %s: got %d, want %d: %.180s", s.app.cluster.Self().ID, w.Code, want, w.Body.String())
		}
		return w.Body.String()
	}
	// Stall the play table itself. The owner must be able to answer from
	// its valid cached record while the first checkpoint is blocked.
	lockCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	tx, err := b.db.BeginTx(lockCtx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(lockCtx, "LOCK TABLE clusterplayback_plays IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	blocked := time.Now()
	read(first, 200)
	read(first, 200)
	if delay := time.Since(blocked); delay >= time.Second {
		t.Fatalf("cached reads waited for a checkpoint: %v", delay)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	until(t, "playlist checkpoint", func() bool {
		r, err := a.playStore().Lookup(ctx, "live", info.ID)
		if err != nil {
			return false
		}
		p, err := decodeLive(r)
		return err == nil && p.position.Next >= 2
	})
	start := time.Now()
	read(second, 200)
	t.Logf("same worker through second door in %v", time.Since(start))
	if !a.livetv.Running(info.ID) || b.livetv.Running(info.ID) {
		t.Fatal("reading through the second door displaced the working input")
	}
	if err := second.Stop(frontend.ByViewer(ctx), info.ID, viewer); err != nil {
		t.Fatal(err)
	}
	read(first, 404)
	read(second, 404)

	// A 0.4.2 peer has no PlayTakeover capability. A local tune still
	// receives a worker tag, with no play record for the cluster to claim.
	a.playStore().SetEnabled(false)
	legacy := livetv.WithViewerRoute(ctx, liveRoute(a.cluster.Self()), false, nil)
	info, err = a.livetv.Frontend().TuneWithSession(legacy, viewer, ch.ID, core.ClientCaps{ClientID: "legacy"}, "old-tv")
	if err != nil {
		t.Fatal(err)
	}
	if livetv.SessionRoute(info.ID) == "" {
		t.Fatal("missing legacy worker tag")
	}
	if known, err := a.playStore().Known(ctx, "live", info.ID); err != nil || known {
		t.Fatalf("legacy registration: %t %v", known, err)
	}
	read(first, 200)
	read(second, 200)
	if err := (sessionLive{app: a, service: a.livetv}).TouchLiveSession(ctx, viewer, info.ID); err != nil {
		t.Fatal(err)
	}
	if err := first.Stop(frontend.ByViewer(ctx), info.ID, viewer); err != nil {
		t.Fatal(err)
	}
	if a.livetv.Running(info.ID) {
		t.Fatal("legacy worker kept running")
	}
}

// A fresh worker boot makes the old address unusable, even if a paused
// process still owns a login. Recovery may only use normal slot admission.
func TestLiveNewBootKeepsProviderHold(t *testing.T) {
	pair := newServerPair(t)
	a, b := pair.apps[0], pair.apps[1]
	ctx := t.Context()
	until(t, "takeover peer", func() bool { return a.playStore().Enabled() })
	worker := b.cluster.Self()
	old := "00000000-0000-8000-8000-" + livetv.ViewerRoute(worker.ID, "previous-boot")
	rec, err := a.playStore().Save(ctx, playstate.PlayRecord{Kind: "live", ID: old, Viewer: pair.owner, Device: "tv", Payload: []byte("{}")})
	if err != nil {
		t.Fatal(err)
	}
	defer a.playStore().Stop(ctx, rec)
	for _, tc := range []struct {
		name string
		hold time.Duration
	}{{"renewing viewer", 6 * time.Second}, {"recording sharing the line", livetv.LoginPlaceFor}} {
		t.Run(tc.name, func(t *testing.T) {
			holder := worker.ID + ".still-held"
			p := &routedPlay{id: old, current: old, worker: worker.ID, boot: "previous-boot", holder: holder, record: rec}
			until := time.Now().Add(tc.hold).UnixMilli()
			if _, err := b.db.ExecContext(ctx, "INSERT INTO livetv_login_slots(source_id,login_id,slot,holder,until_ms) VALUES (?,?,0,?,?)", tc.name, "primary", holder, until); err != nil {
				t.Fatal(err)
			}
			defer b.db.ExecContext(ctx, "DELETE FROM livetv_login_slots WHERE source_id=?", tc.name)
			if tc.hold != livetv.LoginPlaceFor {
				held, _, err := b.livetv.RenewViewerPlaces(ctx, worker.ID, []string{holder}, tc.hold)
				if err != nil || len(held) != 1 {
					t.Fatal("old holder did not renew", err)
				}
			}
			// A new boot is not proof that the old process has ended.
			lost := make(chan bool, 1)
			go func() { lost <- a.lostLiveWorker(ctx, p, old) }()
			select {
			case <-lost:
				t.Fatal("taken over while its place stands")
			case <-time.After(time.Second):
			}
			var remaining int64
			err := b.db.QueryRowContext(ctx, "SELECT until_ms FROM livetv_login_slots WHERE source_id=? AND holder=?", tc.name, holder).Scan(&remaining)
			if err != nil || remaining < until-1000 {
				t.Fatalf("boot change freed or shortened a live provider hold: %v, %d", err, remaining)
			}
			if _, err := b.db.ExecContext(ctx, "UPDATE livetv_login_slots SET until_ms=0 WHERE source_id=?", tc.name); err != nil {
				t.Fatal(err)
			}
			if !<-lost {
				t.Fatal("previous boot still routable once its place ran out")
			}
		})
	}
}

// A coordinator that stays connected and says nothing holds no player: the door
// goes to the worker. A play nobody has asked for is retired with its record.
func TestLiveSilentCoordinatorAndExpiry(t *testing.T) {
	pair := newServerPair(t)
	ctx := t.Context()
	a, b := pair.apps[0], pair.apps[1]
	for _, server := range pair.apps {
		defer server.startLiveTVPlacement(ctx)()
	}
	until(t, "live placement", func() bool { return a.liveTVWorkAllowed() && b.liveTVWorkAllowed() && a.playStore().Enabled() })
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".ts") {
			fmt.Fprint(w, "channel piece")
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\n/a.ts\n#EXTINF:4,\n/b.ts\n")
	}))
	defer up.Close()
	ch, err := a.livetv.SaveChannel(ctx, livetv.Channel{ID: homedOn("silent", a, b), Name: "Silent", Number: "3", Kind: "iptv", Enabled: true, StreamURL: up.URL + "/index.m3u8"})
	if err != nil {
		t.Fatal(err)
	}
	b.livetv.LineupWritten(ctx)
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	first, second := surfaceLiveTV{app: a, surface: "plex"}, surfaceLiveTV{app: b, surface: "plex"}
	info, err := first.TuneWithSession(ctx, viewer, ch.ID, core.ClientCaps{ClientID: "screen"}, "tv")
	if err != nil {
		t.Fatal(err)
	}
	read := func(s surfaceLiveTV) {
		t.Helper()
		w := httptest.NewRecorder()
		s.ServePlaylist(w, httptest.NewRequestWithContext(ctx, "GET", "/live/index.m3u8", nil), info.ID, viewer)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "#EXTINF:") {
			t.Fatalf("playlist: %d %.180s", w.Code, w.Body.String())
		}
	}
	read(first)
	until(t, "playlist checkpoint", func() bool {
		r, err := a.playStore().Lookup(ctx, "live", info.ID)
		if err != nil {
			return false
		}
		p, err := decodeLive(r)
		return err == nil && p.last != nil
	})
	p, _ := a.routedPlay(info.ID)
	// Only what goes through the coordinator waits for this lock.
	p.mu.Lock()
	func() {
		defer p.mu.Unlock()
		read(second)
	}()

	a.expireTune(p)
	if _, err := a.playStore().Lookup(ctx, "live", info.ID); err != nil {
		t.Fatal("expired a play that its worker still runs:", err)
	}
	// The worker no longer has the session, and its notice of that was lost.
	p.mu.Lock()
	p.current = "00000000-0000-8000-8000-" + liveRoute(a.cluster.Self())
	p.mu.Unlock()
	a.expireTune(p)
	if _, err := b.playStore().Lookup(ctx, "live", info.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("the record of an expired play is still renewed:", err)
	}
	if err := a.livetv.Stop(context.WithoutCancel(ctx), info.ID, viewer); err != nil {
		t.Fatal(err)
	}
}
