package app

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/mediacheck"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/sessions"
)

func TestLiveRetirementExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := cardMember(t, "silent", true)
		id := "00000000-0000-8000-8000-" + liveRoute(n)
		a := &App{cluster: &stubMembership{
			Cluster: cluster.NewSolo(cluster.Local{Identity: cluster.Identity{NodeID: "entry"}}, nil),
			nodes:   func() []cluster.Node { return []cluster.Node{n} },
		}}
		defer a.background.Close()
		a.retireLiveWorker(id, 2)
		synctest.Wait()
		if !a.retiringWorker(id) {
			t.Fatal("gave up before the unresponsive worker could return")
		}
		time.Sleep(core.PausedSessionRetention)
		synctest.Wait()
		if a.retiringWorker(id) || a.background.Idle() != nil {
			t.Fatal("kept retrying after silent session retention")
		}
	})
}

func TestLiveCardTakeover(t *testing.T) {
	t.Setenv(config.AcceptRemoteTranscodesEnv, "")
	ctx := t.Context()
	base := setupTestAppConfigured(t, true, Options{}, func(c *config.Config) { c.Server.InternalAddress = "https://127.0.0.1" })
	if _, err := base.db.ExecContext(ctx, "INSERT INTO auth_users(id,plex_id,username,active,stream_limit,created_at,updated_at) VALUES(2,1,'viewer',1,1,0,0),(3,2,'second',1,1,0,0)"); err != nil {
		t.Fatal(err)
	}
	if err := base.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	var restored atomic.Pointer[string]
	var shared atomic.Pointer[[]string]
	var hold atomic.Bool
	started, release := make(chan struct{}, 1), make(chan struct{}, 1)
	var opens atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".ts") {
			io.WriteString(w, "copied")
			return
		}
		if hold.Load() && strings.Contains(r.URL.Path, "block") {

			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
				return
			case <-release:
			}
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\n/a.ts\n#EXTINF:4,\n/b.ts\n")
	}))
	defer up.Close()
	ca, key := privateIssuerFiles(t, t.TempDir())
	nodes := []cluster.Node{cardMember(t, "one", false), cardMember(t, "two", true), cardMember(t, "three", false)}
	members := func() []cluster.Node {
		out := append([]cluster.Node(nil), nodes...)
		if address := restored.Load(); address != nil {
			out[1].InternalAddress = *address
		}
		if hints := shared.Load(); hints != nil {
			out[0].Caps.LiveTVInputs = *hints
		}
		for i := range out {
			out[i].LastSeen = time.Now()
		}
		return out
	}
	var servers []*App
	for i, n := range nodes {
		a := cardServer(t, base, n.ID, members)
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
	worker.transcoder = newTestTranscodeManagerForNodeControl(t, true)
	for index, name := range []string{
		"copy", "convert", "two", "block-switch", "block-stop", "block-overlap", "format", "expire", "hang", "owner", "jellyfin", "jellyfin-line", "revoked",
		"partition", "partition-stop-first", "partition-card", "notice", "slow-reset", "different-entry", "switch-notice", "reboot", "activity",
	} {
		encode := name == "convert"
		t.Run(name, func(t *testing.T) {
			defer restored.Store(nil)
			switchEntry := name == "different-entry" || name == "switch-notice"
			hub := clusterbus.NewHub()
			for _, a := range servers {
				a.background.Close()
				a.background = appWork{}
				tc := &liveTestTranscoder{probed: &core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{
					{Index: 0, Type: "video", Codec: "h264", Width: 1280, Height: 720, FrameRate: 30},
					{Index: 1, Type: "audio", Codec: "aac", Channels: 2, SampleRate: 48000},
				}}, recoveryStarts: make(chan core.Decision, 8)}
				var pb core.Playback
				if switchEntry || name == "activity" {
					mgr, err := playback.New(playback.Deps{DB: base.db, Cluster: hub.Node(a.cluster.Self().ID), Resolver: ticketTestResolver{}, Engine: stubKindEngine{}, Transcoder: stubKindTranscoder{}, Catalog: stubKindCatalog{}, SelectProfile: func(core.ClientCaps, *core.User, string) core.QualityProfile { return core.QualityProfile{} }}, config.Config{}, playback.Options{DataDir: t.TempDir()})
					if err != nil {
						t.Fatal(err)
					}
					defer mgr.Close()
					a.playback, pb = mgr, mgr
					defer func() { a.playback = nil }()
				}
				s, err := livetv.New(livetv.Options{Playback: pb, DB: base.db, Sealer: base.cfg, Node: a.cluster.Self().ID, Clustered: func() bool { return true }, Transcoder: tc, SessionExpired: a.liveTVSessionExpired, ConfirmAdmission: func(_ context.Context, u *core.User, _ bool, _ time.Time) (*core.User, error) {
					opens.Add(1)
					return u, nil
				}})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				a.livetv = s
			}
			ch, err := worker.livetv.SaveChannel(ctx, livetv.Channel{ID: name, Name: name, Number: strconv.Itoa(index + 1), Kind: "iptv", Enabled: true, StreamURL: up.URL + "/" + name + ".m3u8"})
			if err != nil {
				t.Fatal(err)
			}
			if name == "two" || name == "jellyfin-line" {
				if _, err := worker.livetv.ImportSource(ctx, livetv.Source{ID: "limited", Name: "Limited", Playlist: "#EXTM3U\n#EXTINF:-1 tvg-id=\"x\",X\n" + up.URL + "/limited.m3u8\n", LoginPool: true, MaxConnections: 1, TuneGapSeconds: -1}); err != nil {
					t.Fatal(err)
				}
				list, err := worker.livetv.Channels(ctx)
				if err != nil {
					t.Fatal(err)
				}
				for _, c := range list {
					if c.Name == "X" {
						ch = c
					}
				}
				if ch.Name != "X" {
					t.Fatal("no limited channel")
				}
			}
			var hung atomic.Bool
			var slow atomic.Bool
			var checks atomic.Int32
			confirmed := make(chan struct{})
			listen := func(worker *App) *httptest.Server {
				remote := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					r, peer, e := privateRequest(worker.deployment.guard, r)
					if e != nil {
						http.Error(w, e.Error(), 403)
						return
					}
					if r.URL.Path == privatePortCheck {
						w.WriteHeader(204)
						return
					}
					if slow.Load() {
						if strings.HasSuffix(r.URL.Path, "/running") {
							switch checks.Add(1) {
							case 1:
								conn, _, err := w.(http.Hijacker).Hijack()
								if err != nil {
									t.Error(err)
									return
								}
								raw := conn.(*tls.Conn).NetConn().(*net.TCPConn)
								raw.SetLinger(0)
								raw.Close()
								return
							case 2:
								close(confirmed)
							}
						}
						if strings.Contains(r.URL.Path, "/media/") {
							select {
							case <-confirmed:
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
					worker.receiveLiveTVWorker(w, r, peer)
				}))
				remote.TLS = worker.deployment.guard.ServerTLS()
				remote.StartTLS()
				return remote
			}
			remote := listen(worker)
			defer remote.Close()
			nodes[1].InternalAddress = remote.URL
			if name == "two" {
				front := listen(servers[0])
				defer front.Close()
				nodes[0].InternalAddress = front.URL
				defer func() { shared.Store(nil); nodes[0].InternalAddress = "https://127.0.0.1:1" }()
			}
			for _, a := range servers {
				a.livetv.LineupWritten(ctx)
				a.noteMembers(members(), time.Now(), true)
			}
			a := servers[0]
			defer worker.background.Close()
			defer servers[2].background.Close()
			defer a.background.Close()
			if name == "notice" || name == "switch-notice" {
				// Deliver notices independently of the private listener.
				for _, pair := range [][2]*App{{a, worker}, {worker, a}} {
					from, to := pair[0], pair[1]
					from.subscribeLiveTVWorker()
					defer from.closers[len(from.closers)-1]()
					defer from.cluster.Subscribe(liveTVNoticeTopic, func(raw []byte) {
						var msg liveTVNotice
						if json.Unmarshal(raw, &msg) == nil && (from == worker && msg.Kind == "expired" || from == a && msg.Kind == "superseded") {
							_ = to.cluster.Publish(ctx, liveTVNoticeTopic, raw)
						}
					})()
				}
			}
			a.probeAutoPrivatePeers(ctx, map[string]time.Time{})
			l := sessionLive{app: a, service: a.livetv, cached: a.catalog.CachedGet}
			u := &core.User{ID: 2, Username: "viewer"}
			caps := core.ClientCaps{ClientID: "screen", LiveRecoveryEncode: encode, TranscodeVideoCodecs: []string{"h264"}, TranscodeAudioCodecs: []string{"aac"}}
			if strings.HasPrefix(name, "jellyfin") {
				checkJellyfinTakeover(t, l, worker, ch, u, caps, &hung)
				return
			}
			id, err := l.Tune(ctx, u, ch.ID, caps, "client")
			if err != nil || !worker.livetv.Running(id) {
				t.Fatalf("tune %q: %v", id, err)
			}
			if name == "revoked" {
				defer l.Stop(ctx, u, id)
				surface := surfaceLiveTV{app: a, surface: "plex"}
				get := func() *httptest.ResponseRecorder {
					w := httptest.NewRecorder()
					surface.ServePlaylist(w, httptest.NewRequestWithContext(ctx, "GET", "/live/index.m3u8", nil), id, u)
					return w
				}
				if w := get(); w.Code != 200 || !strings.Contains(w.Body.String(), "#EXTINF:") {
					t.Fatal(w.Code, w.Body.String())
				}
				ch.HiddenApps = []string{"plex"}
				if _, err := a.livetv.SaveChannel(ctx, ch); err != nil {
					t.Fatal(err)
				}
				if err := l.Allowed(core.WithLiveApp(ctx, "plex"), u, ch.ID); err == nil {
					t.Fatal("channel still allowed")
				}
				hung.Store(true)
				defer hung.Store(false)
				if w := get(); w.Code == 200 || strings.Contains(w.Body.String(), "#EXTINF:") {
					t.Fatal("replayed a revoked channel")
				}
				return
			}
			read := func(tail string) string {
				t.Helper()
				w := httptest.NewRecorder()
				bounded, cancel := context.WithTimeout(ctx, 12*time.Second)
				defer cancel()
				l.Serve(w, httptest.NewRequest("GET", "/player/"+tail, nil).WithContext(bounded), u, id, tail, "./")
				if w.Code != 200 {
					t.Fatalf("%s got %d %s", tail, w.Code, w.Body.String())
				}
				return w.Body.String()
			}
			playlist := func() (int, int, string) {
				t.Helper()
				body := read("index.m3u8")
				_, seq, _ := strings.Cut(body, "#EXT-X-MEDIA-SEQUENCE:")
				first, _, _ := strings.Cut(seq, "\n")
				n, e := strconv.Atoi(first)
				count := strings.Count(body, "#EXTINF:")
				if e != nil || count == 0 {
					t.Fatalf("empty media list %q", body)
				}
				return n, count, body
			}
			n, count, original := playlist()
			piece := func(n int) {
				t.Helper()
				body := read(fmt.Sprintf("relay/%d.ts", n))
				if encode && !strings.HasPrefix(body, "virtual-ts-segment-") || !encode && body != "copied" {
					t.Errorf("unexpected media %q", body)
				}
			}
			piece(n)
			if got, err := l.LiveVideoEncoded(id); err != nil || got != encode {
				t.Fatalf("before loss encoded %v: %v", got, err)
			}
			var otherID string
			other := &core.User{ID: 3, Username: "second"}
			third := surfaceLiveTV{app: servers[2]}
			if name == "activity" {
				// A pending stop is not evidence that the line was released.
				a.retiringLive.Store(id, struct{}{})
				defer a.retiringLive.Delete(id)
				defer l.Stop(ctx, u, id)
				if list := a.workerLiveSessions(ctx, u, nil); len(list) != 1 || list[0].ID != id {
					t.Error("worker list hid a viewer awaiting Stop")
				}
				owner := ownerPlayback{Playback: a.playback, app: a}
				if list := owner.consoleSessions(ctx); len(list) != 1 || list[0].ID != id {
					t.Errorf("Activity omitted a running session: %v", list)
				}
				return
			}
			if name == "slow-reset" {
				slow.Store(true)
				playlist()
				slow.Store(false)
				if _, current := a.routedPlay(id); current != id || checks.Load() < 2 || !worker.livetv.Running(id) {
					t.Fatal("one reset displaced a healthy worker")
				}
				_ = l.Stop(ctx, u, id)
				return
			}
			if switchEntry {
				servers[2].probeAutoPrivatePeers(ctx, map[string]time.Time{})
				b, e := worker.livetv.SaveChannel(ctx, livetv.Channel{ID: "third-" + name, Name: "Other", Number: strconv.Itoa(100 + index), Kind: "iptv", Enabled: true, StreamURL: up.URL + "/other.m3u8"})
				if e != nil {
					t.Fatal(e)
				}
				next, e := third.TuneWithSession(ctx, u, b.ID, caps, "next")
				if e != nil || worker.livetv.Running(id) || !worker.livetv.Running(next.ID) {
					t.Fatal("switch through third server", e)
				}
				if p, _ := servers[2].routedPlay(next.ID); p != nil {
					defer servers[2].forgetTune(p)
				}
				if idle := worker.background.Idle(); idle != nil {
					<-idle
				}
				if name == "switch-notice" {
					if p, _ := a.routedPlay(id); p != nil {
						t.Error("switch left the old address mapped")
					}
				}
				remote.Close()
				hub.Kill("two")
				w := httptest.NewRecorder()
				l.Serve(w, httptest.NewRequest("GET", "/", nil), u, id, "index.m3u8", "./")
				if p, _ := a.routedPlay(id); p != nil || w.Code == 200 || len(a.livetv.ViewingSessions()) != 0 {
					t.Fatalf("old channel resurrected after switch, status %d", w.Code)
				}
				return
			}
			if name == "two" {
				servers[2].probeAutoPrivatePeers(ctx, map[string]time.Time{})
				joined, e := third.TuneWithSession(ctx, other, ch.ID, core.ClientCaps{ClientID: "other"}, "two")
				if e != nil || !worker.livetv.Running(joined.ID) {
					t.Fatal("second tune", e)
				}
				otherID = joined.ID
				w := httptest.NewRecorder()
				third.ServePlaylist(w, httptest.NewRequest("GET", "/", nil), otherID, other)
				if w.Code != 200 {
					t.Fatal(w.Code)
				}
				// Simulate the old claim expiring without waiting for the clock.
				for _, old := range []string{id, otherID} {
					if e := worker.livetv.Stop(ctx, old, &core.User{IsOwner: true}); e != nil {
						t.Fatal(e)
					}
				}
			}
			if name == "expire" {
				a.cleanupLiveTVSession(id)
				if p, _ := a.routedPlay(id); p != nil {
					t.Error("expired mapping")
				}
				return
			}
			if name == "partition-card" {
				backup := servers[2]
				backup.transcoder = newTestTranscodeManagerForNodeControl(t, true)
				standby := listen(backup)
				defer standby.Close()
				original := nodes[2]
				t.Cleanup(func() { nodes[2] = original })
				nodes[2].InternalAddress = standby.URL
				nodes[2].Caps.HardwareEncoderWorking = true
				for _, s := range servers {
					s.noteMembers(members(), time.Now(), true)
				}
				a.probeAutoPrivatePeers(ctx, map[string]time.Time{})
			}
			if name == "hang" {
				hung.Store(true)
			} else {
				remote.Close()
			}
			if name == "reboot" {
				boot := nodes[1].Incarnation
				t.Cleanup(func() { nodes[1].Incarnation = boot })
				nodes[1].Incarnation = "next-boot"
				a.noteMembers(members(), time.Now(), true)
			}
			if strings.HasPrefix(name, "block") {
				opens.Store(0)
				hold.Store(true)
				defer hold.Store(false)
				out := make(chan int, 2)
				ask := func() {
					w := httptest.NewRecorder()
					l.Serve(w, httptest.NewRequest("GET", "/", nil), u, id, "index.m3u8", "./")
					out <- w.Code
				}
				go ask()
				select {
				case <-started:
				case c := <-out:
					t.Fatal("opening failed", c)
				}
				p, _ := a.routedPlay(id)
				p.mu.Lock()
				done := p.opening
				p.mu.Unlock()
				switch name {
				case "block-overlap":
					if c := <-out; c != 200 {
						t.Fatalf("pending returned %d", c)
					}
					go ask()
				case "block-switch":
					b, e := a.livetv.SaveChannel(ctx, livetv.Channel{ID: "replacement", Name: "replacement", Number: "90", Kind: "iptv", Enabled: true, StreamURL: up.URL + "/replacement.m3u8"})
					if e != nil {
						t.Error(e)
					}
					nodes[1].Live = false
					a.noteMembers(members(), time.Now(), true)
					t.Cleanup(func() { nodes[1].Live = true })
					next, e := l.Tune(ctx, u, b.ID, caps, "new")
					if e != nil {
						t.Error(e)
					}
					defer l.Stop(ctx, u, next)
				case "block-stop":
					_ = l.Stop(ctx, u, id)
				}
				hold.Store(false)
				release <- struct{}{}
				<-done
				code := <-out
				select {
				case <-release:
				default:
				}
				select {
				case <-started:
				default:
				}
				if name == "block-overlap" {
					if opens.Load() != 1 || code != 200 {
						t.Errorf("opens %d, status %d", opens.Load(), code)
					}
					_ = l.Stop(ctx, u, id)
				} else {
					if p, _ := a.routedPlay(id); p != nil {
						t.Error("mapping survived switch or stop")
					}
					for _, s := range a.livetv.ViewingSessions() {
						if s.LiveChannel.ID == ch.ID {
							t.Error("old channel resumed")
						}
					}
				}
				return
			}
			if name == "format" {
				if _, e := a.livetv.SaveChannel(ctx, livetv.Channel{ID: ch.ID, Name: name, Number: ch.Number, Kind: "iptv", Enabled: true, Transcode: true, StreamURL: up.URL + "/changed.m3u8"}); e != nil {
					t.Fatal(e)
				}
				w := httptest.NewRecorder()
				l.Serve(w, httptest.NewRequest("GET", "/", nil), u, id, "index.m3u8", "./")
				if w.Code != http.StatusGone || len(a.livetv.ViewingSessions()) > 0 {
					t.Errorf("continued across changed format, status %d", w.Code)
				}
				return
			}
			if encode {
				if err := l.AllowedSession(ctx, u, ch.ID, id); err != nil {
					t.Errorf("broker access after loss: %v", err)
				}
			}
			next, _, body := playlist()
			if name == "hang" && body == original {
				p, _ := a.routedPlay(id)
				p.mu.Lock()
				opening := p.opening
				p.mu.Unlock()
				if opening != nil {
					<-opening
				}
				next, _, body = playlist()
			}
			if next < n+count || !strings.Contains(body, "#EXT-X-DISCONTINUITY\n") {
				t.Errorf("restarted list after %d + %d: %s", n, count, body)
			}
			piece(next)
			if name == "notice" || name == "reboot" {
				if idle := a.background.Idle(); idle != nil {
					<-idle
				}
				if a.retiringWorker(id) {
					t.Fatal("retirement not cleared")
				}
				if name == "notice" && worker.livetv.Running(id) {
					t.Fatal("cluster notice left the superseded viewer running")
				}
				if name == "reboot" && !worker.livetv.Running(id) {
					t.Fatal("sent Stop across a boot change")
				}
			}
			if strings.HasPrefix(name, "partition") {
				replacement := a
				if name == "partition-card" {
					replacement = servers[2]
				}
				if len(replacement.livetv.ViewingSessions()) != 1 || !worker.livetv.Running(id) {
					t.Fatal("expected a replacement and an isolated worker")
				}
				restore := func() {
					srv := listen(worker)
					t.Cleanup(srv.Close)
					restored.Store(&srv.URL)
					a.noteMembers(members(), time.Now(), true)
				}
				if name != "partition-stop-first" {
					restore()
				}
				if err := l.Stop(ctx, u, id); err != nil || len(replacement.livetv.ViewingSessions()) != 0 {
					t.Fatalf("replacement survived stop: %v", err)
				}
				if name == "partition-stop-first" {
					restore()
					if idle := a.background.Idle(); idle != nil {
						<-idle
					}
				}
				w := httptest.NewRecorder()
				l.Serve(w, httptest.NewRequest("GET", "/player/index.m3u8", nil), u, id, "index.m3u8", "./")
				if w.Code == 200 || worker.livetv.Running(id) {
					t.Errorf("previous session still available after Stop: old running=%v playlist=%d", worker.livetv.Running(id), w.Code)
				}
				return
			}
			w := httptest.NewRecorder()
			l.Serve(w, httptest.NewRequest("GET", "/", nil), u, id, fmt.Sprintf("relay/%d.ts", n+count-1), "./")
			if w.Code != 404 {
				t.Errorf("old piece returned %d", w.Code)
			}
			if name == "two" {
				hints := a.livetv.LiveInputHints()
				shared.Store(&hints)
				servers[2].noteMembers(members(), time.Now(), true)
				w := httptest.NewRecorder()
				third.ServePlaylist(w, httptest.NewRequest("GET", "/", nil), otherID, other)
				if w.Code != 200 || len(a.livetv.ViewingSessions()) != 2 {
					t.Errorf("second viewer got %d, viewers on first = %d", w.Code, len(a.livetv.ViewingSessions()))
				}
				if err := third.Stop(ctx, otherID, other); err != nil {
					t.Error(err)
				}
				piece(next)
			}
			if name == "copy" {
				list := (surfaceLiveTV{app: a}).Sessions(ctx, u)
				if len(list) != 1 || list[0].ID != id {
					t.Error("Plex lookup lost public session")
				}
				for _, manifest := range []string{original, body} {
					var uri string
					for _, line := range strings.Split(manifest, "\n") {
						if strings.Contains(line, frontend.StreamGrantParam+"=") {
							uri = strings.TrimPrefix(line, "./")
							break
						}
					}
					req := httptest.NewRequest("GET", "/livetv/sessions/"+id+"/0/"+uri, nil)
					if _, ok := (surfaceLiveTV{app: a}).AuthenticateMediaGrant(req, func(context.Context, int64) *core.User { return u }); !ok {
						t.Error("listed grant rejected")
					}
					req.URL.RawQuery = frontend.StreamGrantParam + "=wrong"
					if _, ok := (surfaceLiveTV{app: a}).AuthenticateMediaGrant(req, func(context.Context, int64) *core.User { return u }); ok {
						t.Error("wrong grant accepted")
					}
				}
			}
			if err := l.TouchLiveSession(ctx, u, id); err != nil {
				t.Errorf("touch: %v", err)
			}
			if info, e := (surfaceLiveTV{app: a}).Session(ctx, id, u); e != nil || info.ID != id {
				t.Errorf("public session after takeover %q: %v", info.ID, e)
			}
			if got, err := l.LiveVideoEncoded(id); err != nil || got != encode {
				t.Errorf("after loss encoded %v: %v", got, err)
			}
			if name == "owner" {
				current := a.livetv.ViewingSessions()[0].ID
				if e := a.stopOwnerSession(current); e != nil {
					t.Fatal(e)
				}
			} else if err := l.Stop(ctx, u, id); err != nil || len(a.livetv.ViewingSessions()) != 0 {
				t.Fatalf("stop after takeover: %v", err)
			}
			if p, _ := a.routedPlay(id); p != nil {
				t.Error("mapping survived stop")
			}
		})
	}
}

func TestLiveTakeoverRequiresMatchingFormat(t *testing.T) {
	makeFormat := func(container, video, audio string) liveFormat {
		return outputFormat(&core.MediaInfo{Container: container, Streams: []core.StreamInfo{{Type: "video", Codec: video}, {Type: "audio", Codec: audio}}})
	}
	first := makeFormat("mpegts", "h264", "aac")
	for _, other := range []liveFormat{makeFormat("fmp4", "h264", "aac"), makeFormat("mpegts", "hevc", "aac"), makeFormat("mpegts", "h264", "ac3")} {
		if other == first {
			t.Errorf("allowed change to %+v", other)
		}
	}
}

// Exercise the public master alias, including the broker's access check
// before it dispatches live/index.m3u8 to the relay.
func checkJellyfinTakeover(t *testing.T, l sessionLive, worker *App, ch livetv.Channel, u *core.User, caps core.ClientCaps, hung *atomic.Bool) {
	ctx := t.Context()
	active := func(context.Context, int64) (*core.Viewer, error) { return u, nil }
	events := sessions.NewEventBus(nil, active)
	defer events.Close()
	b, err := sessions.NewBroker(sessions.BrokerDeps{SurfacePolicy: sessionPolicy, Live: l, Playback: &liveTestPlayback{},
		Lookup: func(context.Context, *core.Viewer, core.Device, core.RatingKey) (*core.Title, error) {
			return nil, core.ErrNotFound
		},
		Transcoder: activityTranscoder{}, Progress: activityProgress{}, ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit: func(*core.Viewer) int { return 0 }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {}, Events: events})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(ctx)
	defer hung.Store(false)
	front, err := (mediabrowser.Jellyfin{MachineID: "test"}).Mount(ctx, frontend.Host{Identity: frontendtest.Identity{}, Sessions: sessions.BindSurface(b, "jellyfin")})
	if err != nil {
		t.Fatal(err)
	}
	defer front.Close(ctx)
	dev := core.Device{ID: caps.ClientID}
	plan, err := b.Plan(ctx, frontend.PlanRequest{Viewer: u, Device: dev, Protocol: "jellyfin", Channel: ch.ID, Caps: caps})
	if err != nil {
		t.Fatal(err)
	}
	session, err := b.Open(ctx, frontend.OpenRequest{Viewer: u, Device: dev, Protocol: "jellyfin", PlanID: plan.ID})
	if err != nil {
		t.Fatal(err)
	}
	path, err := b.StartStream(ctx, frontend.SessionAccess{Viewer: u, Device: dev, Protocol: "jellyfin"}, session.ID, frontend.StreamRequest{Format: frontend.StreamHLS})
	if err != nil {
		t.Fatal(err)
	}
	grant, resource, _ := strings.Cut(strings.TrimPrefix(path, "/sessions/media/"+session.ID+"/"), "/")
	if resource != "live/index.m3u8" || len(worker.livetv.ViewingSessions()) != 1 {
		t.Fatal(path)
	}
	item, err := ids.StringGUID(ids.Channel, ch.ID)
	if err != nil {
		t.Fatal(err)
	}
	base := "/jellyfin/Videos/" + item + "/"
	master := base + "master.m3u8?" + url.Values{"MediaGrant": {grant}, "PlaySessionId": {session.ID}, "MediaResource": {resource}}.Encode()
	keeper := mediacheck.Keeper{Down: func() bool { return false }, Alone: func() bool { return false }, Now: time.Now, Window: livetv.LoginPlaceFor, Patience: 100 * time.Millisecond}
	get := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequestWithContext(ctx, "GET", path, nil)
		play, key := b.Piece(r)
		if play == nil || !keeper.Serve(front.Handler(), w, r, play, key, false) {
			t.Fatal("unrecognized media request", path)
		}
		return w
	}
	playlist := func() string {
		t.Helper()
		w := get(master)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "#EXTINF:") {
			t.Fatalf("master returned %d %q", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	piece := func(list string) string {
		for line := range strings.SplitSeq(list, "\n") {
			if strings.HasPrefix(line, "hls1/") {
				return base + line
			}
		}
		t.Fatal("no fragment", list)
		return ""
	}
	before := playlist()
	if w := get(piece(before)); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if ch.SourceID == "limited" {
		res, err := l.app.db.ExecContext(ctx, "UPDATE livetv_login_slots SET holder='crashed',until_ms=? WHERE source_id=?", time.Now().Add(livetv.LoginPlaceFor).UnixMilli(), ch.SourceID)
		if err != nil {
			t.Fatal(err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			t.Fatal("expected one claim", n)
		}
	}
	hung.Store(true)
	if got := playlist(); got != before {
		t.Fatal("lost last playable list", got)
	}
	if ch.SourceID == "limited" {
		if w := get(piece(before)); w.Code != 503 || w.Header().Get("Retry-After") != "1" {
			t.Fatalf("pending piece %d %v", w.Code, w.Header())
		}
	}
	for {
		list := playlist()
		if list == before {
			continue
		}
		if !strings.Contains(list, "#EXT-X-DISCONTINUITY\n") || len(l.service.ViewingSessions()) != 1 {
			t.Fatal("missing continuation", list)
		}
		if w := get(piece(list)); w.Code != 200 {
			t.Fatal("new fragment", w.Code)
		}
		break
	}
}

func TestLiveTakeoverPendingReply(t *testing.T) {
	p := &routedPlay{id: "public", current: "worker", tune: liveTVWorkRequest{ViewerID: 2}, opening: make(chan struct{}), expire: time.NewTimer(time.Hour)}
	defer p.expire.Stop()
	r := httptest.NewRequest(http.MethodGet, "/live/index.m3u8", nil)
	in := liveTVMediaRequest{ID: p.current, Surface: "vela", ViewerID: 2}
	pw := &livePlaylistWriter{ResponseWriter: httptest.NewRecorder(), from: []byte("/worker/"), to: []byte("/public/")}
	pw.Header().Set("X-Ether-Live-Media-Sequence", "9")
	pw.Header().Set("X-Ether-Live-Window-Start", "3.500")
	pw.buf.WriteString("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:9\n#EXTINF:4,\n/worker/9.ts\n")
	p.playlist(p.current, "playlist", in, pw)
	// An older request finishing late cannot roll back the cached list.
	pw.buf.Reset()
	pw.buf.WriteString("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:8\n#EXTINF:4,\n/worker/8.ts\n")
	p.playlist(p.current, "playlist", in, pw)
	allowed := func() error { return nil }
	w := httptest.NewRecorder()
	if !p.pendingReply(w, r, "playlist", in, allowed) || w.Code != 200 || !strings.Contains(w.Body.String(), "/public/9.ts") || w.Header().Get("X-Ether-Live-Media-Sequence") != "9" || w.Header().Get("X-Ether-Live-Window-Start") != "3.500" {
		t.Fatal(w.Code, w.Header(), w.Body.String())
	}
	reject := func(in liveTVMediaRequest) {
		t.Helper()
		if p.pendingReply(httptest.NewRecorder(), r, "playlist", in, allowed) {
			t.Fatal("replayed scoped list", in)
		}
	}
	// A check that nobody could answer is no refusal; a refusal is one.
	for err, status := range map[error]int{context.DeadlineExceeded: 0, sql.ErrConnDone: 0, core.ErrUnauthorized: http.StatusNotFound} {
		w := httptest.NewRecorder()
		answered := p.pendingReply(w, r, "playlist", in, func() error { return err })
		if answered != (status != 0) || answered && w.Code != status || !answered && (w.Body.Len() != 0 || len(w.Header()) != 0) {
			t.Fatal(err, answered, w.Code, w.Header(), w.Body.String())
		}
	}
	other := in
	other.ViewerID++
	reject(other)
	other = in
	other.Delegated = true
	reject(other)
	other = in
	other.Surface = "plex"
	reject(other)
	other = in
	other.Base = "/another-grant/"
	reject(other)
	p.workerLost(time.Now().Add(-liveRecoveryBudget))
	p.workerLost(time.Now())
	reject(in)
	pw.buf.Reset()
	pw.buf.WriteString("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:10\n#EXTINF:4,\n/worker/10.ts\n")
	p.playlist(p.current, "playlist", in, pw)
	if !p.pendingReply(httptest.NewRecorder(), r, "playlist", in, allowed) {
		t.Fatal("fresh playlist did not reset loss budget")
	}
	p.opening = nil
	reject(in)
}
