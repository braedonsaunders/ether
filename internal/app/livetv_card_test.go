package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/nodewire"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/stats"
)

func cardMember(t *testing.T, id string, working bool) cluster.Node {
	t.Helper()
	n := cluster.Node{ID: id, Live: true, LastSeen: time.Now(), ProtocolVersion: 1, Incarnation: "boot-" + id, InternalAddress: "https://127.0.0.1:1"}
	n.Caps = cluster.Caps{Transcode: true, HardwareEncoderWorking: working, LiveTVWorker: true, LiveTVPlacement: true}
	if err := json.Unmarshal([]byte(`{"liveTVRelay":true}`), &n.Caps); err != nil {
		t.Fatal(err)
	}
	return n
}

func cardServer(t *testing.T, base *App, id string, members func() []cluster.Node) *App {
	t.Helper()
	c := fakeClusteredPG{cluster.NewSolo(cluster.Local{Identity: cluster.Identity{NodeID: id}}, nil)}
	a := &App{cfg: base.cfg, log: base.log, db: base.db, dbAvail: base.dbAvail, users: base.users, catalog: base.catalog, safety: base.safety, livetv: base.livetv, cluster: &stubMembership{Cluster: c, nodes: members}, deployment: &deploymentRuntime{autoManaged: true}}
	a.liveTVWorker.Store(true)
	a.liveTVRequests.Store(&lifecycle.Group{})
	a.noteMembers(members(), time.Now(), true)
	return a
}

func TestLiveCardPrivateActivation(t *testing.T) {
	t.Setenv(config.AcceptRemoteTranscodesEnv, "")
	base := setupTestAppConfigured(t, true, Options{}, func(c *config.Config) { c.Server.InternalAddress = "https://127.0.0.1" })
	card := newTestTranscodeManagerForNodeControl(t, true)
	for _, tc := range []struct {
		name                     string
		local, peer, other, want bool
	}{
		{"alone", true, false, false, false}, {"no card with peer", false, false, true, true},
		{"card with peer", true, false, true, true}, {"peer has card", false, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodes := []cluster.Node{cardMember(t, "one", tc.local)}
			if tc.other {
				nodes = append(nodes, cardMember(t, "two", tc.peer))
			}
			for i := range nodes {
				nodes[i].ProtocolVersion = 0
				nodes[i].InternalAddress = ""
			}
			a := cardServer(t, base, "one", func() []cluster.Node { return nodes })
			if tc.local {
				a.transcoder = card
			}
			if active, known := a.clusterWantsAutoPrivate(t.Context()); !known || active != tc.want {
				t.Fatalf("private activation %v, known %v, want %v", active, known, tc.want)
			}
			if tc.want {
				return
			}
			stop := a.startAutoFullServerPrivateSupervisor(t.Context())
			stop()
			var rows int
			if err := a.db.QueryRow("SELECT COUNT(*) FROM cluster_private_ca").Scan(&rows); err != nil || rows != 0 || a.privateInternalAddress() != "" || a.privateProtocol() != 0 {
				t.Fatalf("private listener or issuer on inactive server: %v, rows %d", err, rows)
			}
		})
	}
}

// Real private HTTP and viewer admission, with membership supplied explicitly.
// The server the app reached has no copy of the channel.
func TestLiveCardTunePieceAndStop(t *testing.T) {
	t.Setenv(config.AcceptRemoteTranscodesEnv, "")
	ctx := t.Context()
	base := setupTestAppConfigured(t, true, Options{}, func(c *config.Config) { c.Server.InternalAddress = "https://127.0.0.1" })
	origin := setupTestApp(t, true)
	for _, app := range []*App{base, origin} {
		if _, err := app.db.ExecContext(ctx, `INSERT INTO auth_users(id,plex_id,username,active,stream_limit,created_at,updated_at) VALUES(2,1,'viewer',1,1,0,0),(3,2,'second',1,1,0,0)`); err != nil {
			t.Fatal(err)
		}
		if err := app.users.RefreshViewers(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var piece atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".ts") {
			io.WriteString(w, "segment")
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXTINF:4,\n%s.ts\n", piece.Add(1), r.URL.Path)
	}))
	t.Cleanup(upstream.Close)
	playlist := fmt.Sprintf("#EXTM3U\n#EXTINF:-1 tvg-id=\"a\",A\n%s/a.m3u8\n#EXTINF:-1 tvg-id=\"b\",B\n%s/b.m3u8\n", upstream.URL, upstream.URL)
	if _, err := base.livetv.ImportSource(ctx, livetv.Source{ID: "single", Name: "Single", Playlist: playlist, LoginPool: true, MaxConnections: 1, TuneGapSeconds: -1}); err != nil {
		t.Fatal(err)
	}
	nodes := []cluster.Node{cardMember(t, "one", false), cardMember(t, "two", true), cardMember(t, "three", false)}
	var age time.Duration
	members := func() []cluster.Node {
		current := append([]cluster.Node(nil), nodes...)
		for i := range current {
			current[i].LastSeen = time.Now().Add(-age)
		}
		return current
	}
	ca, key := privateIssuerFiles(t, t.TempDir())
	var servers []*App
	for i, n := range nodes {
		a := cardServer(t, base, n.ID, members)
		if i != 1 {
			a.livetv = origin.livetv
		} else {
			a.transcoder = newTestTranscodeManagerForNodeControl(t, true)
		}
		a.deployment = &deploymentRuntime{settings: clusterconfig.Deployment{CAFile: ca, CAKeyFile: key, RootsFile: ca, InternalAddress: n.InternalAddress}}
		if err := a.buildPrivateCredentials(); err != nil {
			t.Fatal(err)
		}
		a.deployment.autoManaged = true
		a.deployment.protocol.Store(1)
		nodes[i].Incarnation = a.cluster.Self().Incarnation
		servers = append(servers, a)
	}
	worker := servers[1]
	var calls atomic.Int32
	var hung, dropPiece, slowPiece, loseStopReply, dropStop atomic.Bool
	remote := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		r, peer, err := privateRequest(worker.deployment.guard, r)
		if err != nil {
			http.Error(w, err.Error(), 403)
			return
		}
		if r.URL.Path == liveTVWorkerPath+"media/segment" {
			if dropPiece.Swap(false) {
				panic(http.ErrAbortHandler)
			}
			if slowPiece.Swap(false) {
				// The fixture delays the first bytes. Assert the media, never wall time.
				select {
				case <-time.After(1500 * time.Millisecond):
				case <-r.Context().Done():
					return
				}
			}
		}
		if hung.Load() {
			io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
			return
		}
		if r.URL.Path == privatePortCheck {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path == liveTVWorkerPath+"control/owner-stop" {
			if dropStop.Swap(false) {
				panic(http.ErrAbortHandler)
			}
			if loseStopReply.Swap(false) {
				worker.receiveLiveTVWorker(httptest.NewRecorder(), r, peer)
				panic(http.ErrAbortHandler)
			}
		}
		worker.receiveLiveTVWorker(w, r, peer)
	}))
	remote.TLS = worker.deployment.guard.ServerTLS()
	remote.StartTLS()
	t.Cleanup(remote.Close)
	nodes[1].InternalAddress = remote.URL
	refresh := func() {
		for _, a := range servers {
			a.noteMembers(members(), time.Now(), true)
		}
	}
	refresh()
	probe := func(a *App) {
		a.probeAutoPrivatePeers(ctx, map[string]time.Time{})
		if !a.livePortReady(nodes[1]) {
			t.Fatal("card failed authenticated background check")
		}
	}
	viewer := &core.User{ID: 2, Username: "viewer", StreamLimit: 1}
	caps := core.ClientCaps{ClientID: "device", ClientIP: "192.0.2.1", Platform: "Fixture", Remote: true, MaxHeight: 720, MaxBitrateKbps: 4000}
	channels, err := base.livetv.Channels(ctx)
	if err != nil || len(channels) != 2 {
		t.Fatal(channels, err)
	}
	t.Run("cold local start", func(t *testing.T) {
		local, e := livetv.New(livetv.Options{DB: base.db, Sealer: base.cfg, Clustered: func() bool { return true }, Node: "one"})
		if e != nil {
			t.Fatal(e)
		}
		defer local.Close()
		servers[0].livetv = local
		defer func() { servers[0].livetv = origin.livetv }()
		public := surfaceLiveTV{app: servers[0]}
		v, e := public.TuneWithSession(ctx, viewer, channels[0].ID, caps, "client")
		if e != nil || !local.Running(v.ID) || calls.Load() != 0 {
			t.Fatalf("cold local start: %v, private calls %d", e, calls.Load())
		}
		if e := public.Stop(ctx, v.ID, viewer); e != nil {
			t.Fatal(e)
		}
	})
	probe(servers[0])
	calls.Store(0)
	first := sessionLive{service: origin.livetv, app: servers[0]}
	third := surfaceLiveTV{app: servers[2]}
	tune := func(ctx context.Context) (string, error) {
		return first.Tune(ctx, viewer, channels[0].ID, caps, "client")
	}
	working := nodes[1]
	for _, reason := range []string{"old worker", "draining", "full", "offline", "alone"} {
		nodes[1] = working
		switch reason {
		case "alone":
			nodes = nodes[:1]
		case "old worker":
			nodes[1].Caps = cluster.Caps{HardwareEncoderWorking: true, Transcode: true, LiveTVWorker: true, LiveTVPlacement: true}
		case "full":
			nodes[1].Caps.LiveTVEncoderBusy = true
		case "draining":
			nodes[1].Draining = true
		case "offline":
			nodes[1].Live = false
		}
		refresh()
		_, _ = tune(ctx)
		if calls.Load() != 0 {
			t.Fatalf("private call with %s", reason)
		}
	}
	nodes = nodes[:3]
	nodes[1] = working
	refresh()
	hung.Store(true)
	if _, _, err, handled := servers[0].routeLiveTune(ctx, viewer, channels[0].ID, nil, caps, "client"); !handled || err == nil || servers[0].livePortReady(nodes[1]) {
		t.Fatal("unanswered admission was replayed or not withdrawn")
	}
	hung.Store(false)
	before := calls.Load()
	if _, _, _, handled := servers[0].routeLiveTune(ctx, viewer, channels[0].ID, nil, caps, "client"); handled || calls.Load() != before {
		t.Fatal("viewer retried failed admission")
	}
	probe(servers[0])
	id, err := tune(ctx)
	if err != nil || !base.livetv.Running(id) {
		t.Fatalf("tune on card: %q, %v (%d calls)", id, err, calls.Load())
	}
	if list := third.Sessions(ctx, viewer); len(list) != 1 || list[0].ID != id {
		t.Error("Plex lookup lost on cold public server")
	}
	probe(servers[2])
	if list := third.Sessions(ctx, viewer); len(list) != 1 || list[0].ID != id || list[0].SubscriptionID < 1<<50 {
		t.Fatalf("Plex subscriptions: %+v", list)
	}
	if info, err := third.Session(ctx, id, viewer); err != nil || info.ID != id {
		t.Fatalf("metadata on third: %v", err)
	}
	if !worker.livetv.HasRoutedViewer() {
		t.Fatal("private line can close under routed viewer")
	}
	held := func() int {
		var n int
		if err := base.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM livetv_login_slots WHERE until_ms>0").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	var login string
	if err := base.db.QueryRowContext(ctx, "SELECT login_id FROM livetv_login_slots WHERE source_id='single'").Scan(&login); err != nil {
		t.Fatal(err)
	}
	if n := held(); n != 1 {
		t.Fatalf("A holds %d provider lines", n)
	}
	if !worker.livetv.KeepsLiveInput(ctx, channels[0].ID) || !worker.livetv.KeepsLiveInput(ctx, channels[1].ID) {
		t.Fatal("active channel ignored")
	}
	// The card has no spare encoder but the single input can be shared.
	if _, err := origin.livetv.ImportSource(ctx, livetv.Source{ID: "single", Name: "Single", Playlist: playlist, LoginPool: true, MaxConnections: 1, TuneGapSeconds: -1}); err != nil {
		t.Fatal(err)
	}
	nodes[1].Caps.LiveTVInputs = worker.livetv.LiveInputHints()
	nodes[1].Caps.LiveTVSessions = 1
	nodes[1].Caps.LiveTVEncoderBusy = true
	refresh()
	other := &core.User{ID: 3, Username: "second", StreamLimit: 1}
	second := caps
	second.ClientID = "second"
	joined, err := third.TuneWithSession(ctx, other, channels[0].ID, second, "second")
	if err != nil || joined.ID == id {
		t.Fatalf("another viewer on A: %q %v", joined.ID, err)
	}
	getPiece := func(session string, who *core.User) bool {
		w := httptest.NewRecorder()
		third.ServeRelaySegment(w, httptest.NewRequest("GET", "/", nil), session, 0, who)
		return w.Code == 200 && w.Body.String() == "segment"
	}
	if !getPiece(joined.ID, other) {
		t.Fatal("no initial piece for second viewer")
	}
	dropPiece.Store(true)
	if getPiece(id, viewer) {
		t.Fatal("aborted piece delivered")
	}
	if !getPiece(joined.ID, other) {
		t.Error("a dropped request froze another viewer")
	}
	if !getPiece(id, viewer) {
		t.Error("a dropped request blocked the next piece")
	}
	if !servers[2].livePortReady(nodes[1]) {
		t.Error("media failure withdrew admission")
	}
	t.Run("overview streams", func(t *testing.T) {
		if n := worker.nodeLoad(); n != 2 || servers[0].nodeLoad() != 0 || servers[2].nodeLoad() != 0 {
			t.Errorf("two routed viewers should count only on the card, got %d", n)
		}
		worker.brokerPlayback = &activityPlayback{entries: map[string]*core.PlaySession{
			"film": {ID: "film"}, "source": {ID: "source", PlaybackGroup: id}, "input": {ID: "input", ClientID: core.ChannelInputClientID("airing", 1)},
		}}
		defer func() { worker.brokerPlayback = nil }()
		if n := worker.nodeLoad(); n != 3 {
			t.Errorf("two viewers plus a film, got %d", n)
		}
	})
	servers[2].deployment.workerPorts = nodewire.WorkerPorts{}
	slowPiece.Store(true)
	if !getPiece(id, viewer) {
		t.Error("cold server timed out on a slow piece")
	}
	if !getPiece(joined.ID, other) {
		t.Error("slow piece blocked another viewer")
	}
	servers[2].deployment.workerPorts.Failed(nodes[1].ID, nodes[1].Incarnation, nodes[1].InternalAddress)
	if !getPiece(joined.ID, other) {
		t.Error("failed admission blocked a running session")
	}
	if err := third.Stop(ctx, joined.ID, other); err != nil {
		t.Errorf("failed admission blocked stop: %v", err)
		first.Stop(ctx, other, joined.ID)
	}
	probe(servers[2])
	if worker.livetv.Running(joined.ID) {
		t.Fatal("viewer still running after stop")
	}
	if load := worker.nodeLoad(); load != 1 {
		t.Errorf("remaining live viewer load %d", load)
	}
	// A viewer actually reading a segment cannot be mistaken for a
	// player that left without sending stop.
	writer := &readingPiece{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
	end := make(chan struct{})
	go func() {
		defer close(end)
		base.livetv.ServeRelaySegment(writer, httptest.NewRequest("GET", "/", nil), id, 0, viewer)
	}()
	select {
	case <-writer.reading:
	case <-end:
		t.Fatal("no media")
	}
	_, err = third.TuneWithSession(ctx, other, channels[1].ID, second, "second")
	close(writer.finish)
	<-end
	if !errors.Is(err, livetv.ErrProviderBusy) || !worker.livetv.Running(id) {
		t.Fatalf("second viewer on B while A holds the line: %v", err)
	}
	nodes[1] = working
	nodes[1].Draining = true
	refresh()
	w := httptest.NewRecorder()
	third.ServeRelaySegment(w, httptest.NewRequest("GET", "/", nil), id, 0, viewer)
	if w.Code != 200 || w.Body.String() != "segment" {
		t.Fatalf("piece via another server: %d %q", w.Code, w.Body.String())
	}
	nodes[1].Draining = false
	refresh()
	next, err := third.TuneWithSession(ctx, viewer, channels[1].ID, caps, "client")
	if err != nil || !base.livetv.Running(next.ID) || base.livetv.Running(id) {
		t.Fatalf("channel change: %q, %v", next.ID, err)
	}
	if err := first.Stop(ctx, viewer, next.ID); err != nil || base.livetv.Running(next.ID) {
		t.Fatalf("stop: %v", err)
	}
	if n := held(); n != 0 {
		t.Fatalf("after stop %d provider lines", n)
	}
	if id, err = tune(ctx); err != nil {
		t.Fatalf("first press after stop: %v", err)
	}
	if err := third.Stop(ctx, id, viewer); err != nil {
		t.Fatal(err)
	}
	if n := held(); n != 0 {
		t.Fatalf("after stop from third server: %d provider lines", n)
	}
	worker.draining.Store(true)
	if _, _, err, handled := servers[0].routeLiveTune(ctx, viewer, channels[0].ID, nil, caps, "client"); handled || err != nil {
		t.Fatalf("stale drain routed: %v", err)
	}
	worker.draining.Store(false)
	if id, err = tune(ctx); err != nil {
		t.Fatalf("first press after drain: %v", err)
	}
	if err := third.Stop(ctx, id, viewer); err != nil {
		t.Fatal(err)
	}
	// Another card with an unreachable address comes first. The worker
	// that is still up receives this press without a second client request.
	nodes[2].Caps.HardwareEncoderWorking = true
	servers[0].deployment.workerPorts.Probed(nodes[2].ID, nodes[2].Incarnation, nodes[2].InternalAddress, time.Now(), true)
	refresh()
	if id, err = tune(ctx); err != nil || !worker.livetv.Running(id) {
		t.Fatalf("second card: %v", err)
	}
	if err := first.Stop(ctx, viewer, id); err != nil {
		t.Fatal(err)
	}
	nodes[2].Caps.HardwareEncoderWorking = false
	t.Run("two missed beats", func(t *testing.T) {
		age = 11 * time.Second
		defer func() { age = 0 }()
		count := calls.Load()
		if _, info, _, ok := servers[0].routeLiveTune(ctx, viewer, channels[0].ID, nil, caps, "client"); ok || calls.Load() != count {
			first.Stop(ctx, viewer, info.ID)
			t.Error("contacted a stale member")
		}
	})
	t.Run("card drains during channel change", func(t *testing.T) {
		id, err := tune(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer base.livetv.Stop(ctx, id, viewer)
		local, e := livetv.New(livetv.Options{DB: base.db, Sealer: base.cfg, Clustered: func() bool { return true }, Node: "one"})
		if e != nil {
			t.Fatal(e)
		}
		defer local.Close()
		servers[0].livetv = local
		defer func() { servers[0].livetv = origin.livetv; nodes[1] = working; worker.draining.Store(false); refresh() }()
		nodes[1].Caps.LiveTVInputs = worker.livetv.LiveInputHints()
		nodes[1].Caps.LiveTVSessions = 1
		nodes[1].Draining = true
		worker.draining.Store(true)
		refresh()
		public := surfaceLiveTV{app: servers[0]}
		for _, test := range []struct {
			who    *core.User
			client core.ClientCaps
		}{{other, caps}, {viewer, second}} {
			_, _, _, _ = servers[0].routeLiveTune(ctx, test.who, channels[1].ID, nil, test.client, "client")
			if !worker.livetv.Running(id) {
				t.Fatal("another device released the line")
			}
		}
		// A previous admission failed, but the card is still reachable while draining.
		servers[0].deployment.workerPorts.Failed(working.ID, working.Incarnation, working.InternalAddress)
		key := working.ID + "|" + working.Incarnation + "|" + working.InternalAddress
		servers[0].probeAutoPrivatePeers(ctx, map[string]time.Time{key: time.Now()})
		if !servers[0].livePortReady(nodes[1]) {
			t.Error("reachable draining server never rechecked")
		}
		servers[0].deployment.workerPorts.Failed(working.ID, working.Incarnation, working.InternalAddress)
		switched, e := public.TuneWithSession(ctx, viewer, channels[1].ID, caps, "client")
		if e != nil {
			t.Errorf("same device change to B while draining: %v, original A still running=%v held=%d", e, worker.livetv.Running(id), held())
			return
		}
		defer public.Stop(ctx, switched.ID, viewer)
		if worker.livetv.Running(id) {
			t.Error("both channels active")
		}
	})
	probe(servers[0])
	hub := clusterbus.NewHub()
	hub.Node("two")
	public := servers[0]
	public.playback, err = playback.New(playback.Deps{DB: base.db, Cluster: hub.Node("one"), Resolver: ticketTestResolver{}, Engine: stubKindEngine{}, Transcoder: stubKindTranscoder{}, Catalog: stubKindCatalog{}, SelectProfile: func(core.ClientCaps, *core.User, string) core.QualityProfile { return core.QualityProfile{} }}, config.Config{}, playback.Options{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer public.playback.Close()
	// Seed the other server's registry snapshot without waiting for a heartbeat.
	mirror := func(t *testing.T, old string) {
		ps := core.PlaySession{ID: old, UserID: viewer.ID, ClientID: caps.ClientID, Client: caps, Origin: "Live TV", LiveChannel: &core.LiveChannel{ID: channels[0].ID}, Liveness: core.SessionLivenessPlaying}
		raw, _ := json.Marshal(ps)
		if _, err := base.db.ExecContext(ctx, "INSERT INTO playback_live_sessions(id,node_id,user_id,client_id,grp,kind,data,updated_at) VALUES(?,'two',?,?,?,'group',?,?)", "group/"+old, viewer.ID, caps.ClientID, old, string(raw), time.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { base.db.Exec("DELETE FROM playback_live_sessions WHERE grp=?", old) })
	}
	t.Run("registry stop without route", func(t *testing.T) {
		v, err := worker.livetv.TuneWithSession(ctx, viewer, channels[0].ID, caps, "client")
		if err != nil || livetv.SessionRoute(v.ID) != "" {
			t.Fatal(v.ID, err)
		}
		defer worker.livetv.Stop(ctx, v.ID, viewer)
		mirror(t, v.ID)
		if err := public.stopOwnerSession(v.ID); err != nil || worker.livetv.Running(v.ID) {
			t.Errorf("untagged channel still running=%t, stop error %v", worker.livetv.Running(v.ID), err)
		}

		films := &activityPlayback{entries: map[string]*core.PlaySession{}}
		worker.brokerPlayback = films
		defer func() { worker.brokerPlayback = nil }()
		film, err := films.Prepare(ctx, viewer, core.MovieKey(1), caps)
		if err != nil {
			t.Fatal(err)
		}
		film.Liveness = core.SessionLivenessPlaying
		raw, _ := json.Marshal(film)
		if _, err := base.db.ExecContext(ctx, "INSERT INTO playback_live_sessions(id,node_id,user_id,client_id,grp,kind,data,updated_at) VALUES(?,'two',?,?,'','session',?,?)", film.ID, viewer.ID, caps.ClientID, string(raw), time.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
		defer base.db.Exec("DELETE FROM playback_live_sessions WHERE id=?", film.ID)
		if ps, ok := (ownerPlayback{app: public}).Session(ctx, film.ID); !ok || ps.Node != "two" {
			t.Fatal("missing film in Activity")
		}
		dropStop.Store(true)
		if err := public.stopOwnerSession(film.ID); err == nil {
			t.Error("reported success without reaching the owner")
		}
		dropStop.Store(false)
		if err := public.stopOwnerSession(film.ID); err != nil || len(films.Sessions()) != 0 {
			t.Errorf("remote film still running=%t, stop error %v", len(films.Sessions()) != 0, err)
		}
	})
	t.Run("owner stop", func(t *testing.T) {
		old, err := tune(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer first.Stop(ctx, viewer, old)
		mirror(t, old)
		if ps, ok := (ownerPlayback{app: public, Playback: public.playback}).Session(ctx, old); !ok || ps.Node != "two" {
			t.Fatal("routed viewer missing from Activity")
		}
		if err := public.stopOwnerSession(old); err != nil || base.livetv.Running(old) || held() != 0 {
			t.Errorf("owner stop did not release viewer: %v", err)
		}
	})
	t.Run("activity stop response", func(t *testing.T) {
		var logs bytes.Buffer
		svc := stats.New(base.db, stats.Options{Playback: public.playback, StopSession: public.stopOwnerSession,
			Logger:        slog.New(slog.NewTextHandler(&logs, nil)),
			SessionExists: public.ownerStopTarget,
		})
		defer svc.Close(ctx)
		post := func(id string, want int) {
			t.Helper()
			w := httptest.NewRecorder()
			svc.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/sessions/"+id+"/stop", strings.NewReader("{}")))
			if w.Code != want {
				t.Errorf("owner stop %d %s, want %d", w.Code, w.Body.String(), want)
			}
		}
		old, err := tune(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer first.Stop(ctx, viewer, old)
		mirror(t, old)
		dropStop.Store(true)
		post(old, 500)
		if !worker.livetv.Running(old) || !strings.Contains(logs.String(), old) || !strings.Contains(logs.String(), "session still running") {
			t.Error("a failed stop must report the session and reason")
		}
		loseStopReply.Store(true)
		post(old, 200)
		if worker.livetv.Running(old) || held() != 0 {
			t.Fatal("lost response did not stop the session")
		}
		post(old, 200) // stale Activity snapshot
		if _, err := base.db.ExecContext(ctx, "DELETE FROM playback_live_sessions WHERE grp=?", old); err != nil {
			t.Fatal(err)
		}
		post(old, 200) // after Activity catches up

		active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
		events := sessions.NewEventBus(nil, active)
		defer events.Close()
		broker, err := sessions.NewBroker(sessions.BrokerDeps{SurfacePolicy: sessionPolicy, Live: first, Playback: public.playback,
			Lookup: func(context.Context, *core.Viewer, core.Device, core.RatingKey) (*core.Title, error) {
				return nil, core.ErrNotFound
			},
			Transcoder: activityTranscoder{}, Progress: activityProgress{}, ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true },
			BitrateLimit: func(*core.Viewer) int { return 0 }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {}, Events: events})
		if err != nil {
			t.Fatal(err)
		}
		defer broker.Close(ctx)
		public.frontends = &frontendRuntime{broker: broker}
		defer func() { public.frontends = nil }()
		device := core.Device{ID: caps.ClientID}
		plan, err := broker.Plan(ctx, frontend.PlanRequest{Viewer: viewer, Device: device, Protocol: "jellyfin", Channel: channels[0].ID, Caps: caps})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := broker.Open(ctx, frontend.OpenRequest{Viewer: viewer, Device: device, Protocol: "jellyfin", PlanID: plan.ID}); err != nil {
			t.Fatal(err)
		}
		rows := worker.livetv.ViewingSessions()
		if len(rows) != 1 {
			t.Fatalf("broker opened %d viewers", len(rows))
		}
		mirror(t, rows[0].ID)
		post(rows[0].ID, 200)
		if worker.livetv.Running(rows[0].ID) || held() != 0 || worker.nodeLoad() != 0 {
			t.Error("broker stop did not release viewer")
		}
	})
	t.Run("switch after card returns", func(t *testing.T) {
		src := livetv.Source{ID: "dual", Name: "Dual", Playlist: strings.NewReplacer("a.m3u8", "c.m3u8", "b.m3u8", "d.m3u8", `"a",A`, `"c",C`, `"b",B`, `"d",D`).Replace(playlist), MaxConnections: 2, TuneGapSeconds: -1}
		for _, svc := range []*livetv.Service{base.livetv, origin.livetv} {
			if _, err := svc.ImportSource(ctx, src); err != nil {
				t.Fatal(err)
			}
		}
		dual, err := origin.livetv.Channels(ctx)
		dual = slices.DeleteFunc(dual, func(c livetv.Channel) bool { return c.SourceID != "dual" })
		if err != nil || len(dual) != 2 {
			t.Fatal(dual, err)
		}
		old, err := base.livetv.TuneWithSession(ctx, viewer, dual[0].ID, caps, "client")
		if err != nil {
			t.Fatal(err)
		}
		defer base.livetv.Stop(ctx, old.ID, viewer)
		mirror(t, old.ID)
		if base.livetv.KeepsLiveInput(ctx, dual[1].ID) {
			t.Fatal("two-line fixture treated as one line")
		}
		nodes[1].Caps.HardwareEncoderWorking = false
		nodes[1].Caps.LiveTVInputs = worker.livetv.LiveInputHints()
		nodes[1].Caps.LiveTVSessions = 1
		nodes[0].Caps.HardwareEncoderWorking = true
		public.transcoder = newTestTranscodeManagerForNodeControl(t, true)
		refresh()
		defer func() {
			public.transcoder = nil
			nodes[0].Caps.HardwareEncoderWorking = false
			nodes[1] = working
			refresh()
		}()
		public.deployment.workerPorts.Failed(working.ID, working.Incarnation, working.InternalAddress)
		before := calls.Load()
		if _, err := first.Tune(ctx, viewer, "missing", caps, "client"); err == nil || !base.livetv.Running(old.ID) {
			t.Fatal("failed press ended previous channel")
		}
		for _, tc := range []struct {
			who    *core.User
			client core.ClientCaps
		}{{other, caps}, {viewer, second}, {viewer, caps}} {
			next, err := first.Tune(ctx, tc.who, dual[1].ID, tc.client, "client")
			if err != nil {
				t.Fatal(err)
			}
			if !origin.livetv.Running(next) {
				t.Fatal("new channel not on returned card")
			}
			if err := first.Stop(ctx, tc.who, next); err != nil {
				t.Fatal(err)
			}
			same := tc.who.ID == viewer.ID && tc.client.ClientID == caps.ClientID
			if !same && calls.Load() != before {
				t.Error("unrelated channel or device probed")
			}
			if base.livetv.Running(old.ID) == same {
				t.Errorf("wrong previous channel state after viewer %d device %q", tc.who.ID, tc.client.ClientID)
			}
		}
	})
	probe(servers[0])
	// An unexpired claim after a hard stop remains fenced. A refused
	// press still carries the provider's explanation through the relay.
	if _, err := base.db.ExecContext(ctx, `INSERT INTO livetv_login_slots(source_id,login_id,slot,holder,until_ms,claimed_ms) VALUES('single',?,0,'lost',?,?)`, login, time.Now().Add(livetv.LoginPlaceFor).UnixMilli(), time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	var lines *core.ProviderConnectionCapError
	if _, err := tune(ctx); !errors.As(err, &lines) || !errors.Is(err, livetv.ErrProviderBusy) || held() != 1 {
		t.Fatalf("lost server's place: %v", err)
	}
	nodes[1].Incarnation = "newboot"
	refresh()
	if servers[2].liveSessionRemote(id) {
		if _, _, err := servers[2].viewerTransport(ctx, id, nil, true); err == nil {
			t.Fatal("old session was sent to a new boot")
		}
	}
	if _, _, err, handled := servers[0].routeLiveTune(ctx, viewer, channels[0].ID, nil, caps, "client"); handled || err != nil {
		t.Fatalf("stale boot did not fall back: %v", err)
	}
}

func TestLiveCardCarriesChoices(t *testing.T) {
	caps := core.ClientCaps{ClientIP: "203.0.113.1", ClientID: "device", Remote: true, MaxHeight: 720, MaxBitrateKbps: 3000,
		LiveRecoveryEncode: true, NativeBrowserLiveHLS: true, DeviceMaxHeight: 1080, DeviceMaxHeightCaptured: true, QualityRuleMaxHeight: 720, QualityRuleMaxBitrateKbps: 3000, UploadBudgetCapKbps: 3000, DeferLivePlaylist: true, Screen: core.ScreenSize{Width: 1920, Height: 1080, Physical: true}, OwnerPlayback: core.OwnerPlaybackCaps{Height: true}}
	pressed := time.Unix(1700000000, 0)
	ctx := core.WithPressed(t.Context(), pressed)
	req := liveTVWorkRequest{Caps: caps, DeferPlaylist: true}
	req.prepareTune(ctx, &App{})
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var in liveTVWorkRequest
	if err = json.Unmarshal(data, &in); err != nil {
		t.Fatal(err)
	}
	ctx = in.restoreTune(t.Context())
	if !reflect.DeepEqual(in.Caps, caps) || !core.Pressed(ctx, pressed.Add(time.Minute)).Equal(pressed) {
		t.Fatalf("lost playback choices: %+v", in.Caps)
	}
}

type readingPiece struct {
	*httptest.ResponseRecorder
	reading, finish chan struct{}
}

func (w *readingPiece) Write(p []byte) (int, error) {
	if w.reading != nil {
		close(w.reading)
		<-w.finish
		w.reading = nil
	}
	return w.ResponseRecorder.Write(p)
}
