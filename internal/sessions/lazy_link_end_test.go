package sessions

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/mediacheck"
	"github.com/braedonsaunders/ether/internal/store"
)

type linkGrants struct {
	surface string
	revoked atomic.Bool
	viewer  atomic.Int64 // who signs in; the first viewer if 0
}

func (g *linkGrants) GrantReference(_ context.Context, surface, _ string) (string, *core.Viewer, error) {
	if surface != g.surface || g.revoked.Load() {
		return "", nil, core.ErrUnauthorized
	}
	if id := g.viewer.Load(); id > 1 {
		return fmt.Sprint("grant-reference-", id), &core.Viewer{ID: id}, nil
	}
	return "grant-reference", &core.Viewer{ID: 1}, nil
}

func (g *linkGrants) ValidateGrantReference(ctx context.Context, surface, _ string, _ int64) error {
	return mediacheck.Check(ctx, "grant", func(ctx context.Context) error {
		_, _, err := g.GrantReference(ctx, surface, "")
		return err
	})
}

// linkServer is one Ether server with stateless links. Two of them share the
// database, the credential and the key, as the servers of a cluster do.
type linkServer struct {
	t      *testing.T
	broker *Broker
	lazy   *lazyStreams
	live   *lazyChannelBackend
}

type linkWorld struct {
	now     time.Time
	blocked atomic.Bool // the viewer was switched off
	limited atomic.Bool // the viewer may not play now
	grants  *linkGrants
	servers [2]*linkServer
}

func newLinkWorld(t *testing.T, surface frontend.Protocol) *linkWorld {
	t.Helper()
	ctx := context.Background()
	db := store.OpenTest(t)
	if _, err := db.Exec(`INSERT INTO auth_users(id,username,title,active,created_at,updated_at) VALUES(1,'viewer','Viewer',1,0,0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO identity_grants(hash,viewer_id,surface,device_id,client,product,version,created,last_used,expires) VALUES('grant-reference',1,?,'device','','','',0,0,?)`, string(surface), time.Now().Add(1000*time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	world := &linkWorld{now: time.Now(), grants: &linkGrants{surface: string(surface)}}
	active := func(_ context.Context, id int64) (*core.Viewer, error) {
		if world.blocked.Load() {
			return nil, core.ErrUnauthorized
		}
		return &core.Viewer{ID: id}, nil
	}
	title := func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: key}, nil
	}
	for i := range world.servers {
		events := NewEventBus(nil, active)
		t.Cleanup(events.Close)
		live := &lazyChannelBackend{}
		live.allowed.Store(true)
		broker, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy, Live: live, Events: events,
			Playback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 9}, Transcoder: &fakeMediaTranscoder{sessions: map[string]*fakeMediaSession{}},
			Progress: &fakeProgress{}, ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return !world.limited.Load() },
			BitrateLimit: func(*core.Viewer) int { return 0 }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
			Now: func() time.Time { return world.now }, Lookup: title, MediaLookup: title})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { broker.Close(ctx) })
		streams, err := NewLazyStreams(db, broker, surface, world.grants, time.Hour, func(*http.Request) bool { return false })
		if err != nil {
			t.Fatal(err)
		}
		if err := EnableStatelessLazyLinks(streams, []byte("one key for both servers")); err != nil {
			t.Fatal(err)
		}
		world.servers[i] = &linkServer{t: t, broker: broker, lazy: streams.(*lazyStreams), live: live}
	}
	return world
}

func (s *linkServer) want(what, path string, code int) {
	s.t.Helper()
	w := httptest.NewRecorder()
	s.lazy.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	if w.Code != code {
		s.t.Errorf("%s: status %d, want %d", what, w.Code, code)
	}
}

// forget ends every playback, as a long pause or a restart does.
func (s *linkServer) forget() {
	s.t.Helper()
	s.broker.mu.Lock()
	devices := map[string]core.Device{}
	for _, entry := range s.broker.lazySessions {
		devices[entry.id] = s.broker.sessions[entry.id].public.Device
	}
	s.broker.mu.Unlock()
	for id, device := range devices {
		access := frontend.SessionAccess{Viewer: &core.Viewer{ID: 1}, Device: device, Protocol: s.lazy.protocol}
		if err := s.broker.Stop(context.Background(), access, id); err != nil {
			s.t.Fatal(err)
		}
	}
}

func (w *linkWorld) link(t *testing.T, kind string, ttl time.Duration) string {
	t.Helper()
	return w.linkAt(t, kind, ttl, netip.Addr{})
}

// linkAt issues a link to a viewer at the address ip.
func (w *linkWorld) linkAt(t *testing.T, kind string, ttl time.Duration, ip netip.Addr) string {
	t.Helper()
	ctx, lazy := context.Background(), w.servers[0].lazy
	if ip.IsValid() {
		ctx = frontend.WithClientIP(ctx, ip)
	}
	if ttl > 0 {
		defer func(was time.Duration) { lazy.ttl = was }(lazy.ttl)
		lazy.ttl = ttl
	}
	req := frontend.PlanRequest{Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "device"}, Protocol: lazy.protocol}
	var path string
	var err error
	switch kind {
	case "list":
		path, err = lazy.IssueLineup(ctx, "credential", req)
		path += "Y2hhbm5lbA/live/index.m3u8"
	case "channel":
		req.Channel = "channel"
		path, err = lazy.Issue(ctx, "credential", req)
	case "film":
		req.Item = core.MovieKey(1)
		req.Intent.Options = core.DecideOptions{DirectPlay: true, DirectStream: true}
		path, err = lazy.IssueHLS(ctx, "credential", req, frontend.StreamRequest{Format: frontend.StreamHLS})
	}
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// A player keeps the addresses of a channel list, and an Xtream player the one
// it was sent to. They play for as long as their credential lives: past the
// hour that 0.4.2 wrote into them, after a pause, a restart and on another
// server. A credential, viewer or limit that changes ends them at once.
func TestAListsLinkLivesAsLongAsItsCredential(t *testing.T) {
	for surface, kind := range map[frontend.Protocol]string{"m3u": "list", "xtream": "channel"} {
		t.Run(string(surface), func(t *testing.T) {
			world := newLinkWorld(t, surface)
			here, there := world.servers[0], world.servers[1]
			entry := world.link(t, kind, time.Hour)
			segment := strings.TrimSuffix(entry, "index.m3u8") + "relay/0.ts"
			here.want("start", entry, 200)
			for range 6 {
				world.now = world.now.Add(25 * time.Minute)
				here.want("playlist while watching", entry, 200)
				here.want("piece while watching", segment, 200)
			}
			if n := here.live.tunes.Load(); n != 1 {
				t.Errorf("watching on opened the channel %d times", n)
			}
			here.forget()
			here.want("after a pause that ended the playback", entry, 200)
			there.want("on the other server", entry, 200)
			world.now = world.now.Add(72 * time.Hour)
			here.want("three days later", entry, 200)

			refused := func(what string) {
				t.Helper()
				here.want(what+", playlist", entry, 404)
				here.want(what+", piece", segment, 404)
				there.want(what+", other server", entry, 404)
			}
			world.blocked.Store(true)
			refused("viewer switched off")
			world.blocked.Store(false)
			world.limited.Store(true)
			refused("viewer may not play now")
			world.limited.Store(false)
			here.live.allowed.Store(false)
			there.live.allowed.Store(false)
			refused("channel not allowed")
			here.live.allowed.Store(true)
			there.live.allowed.Store(true)
			here.want("allowed again", entry, 200)
			world.grants.revoked.Store(true)
			refused("credential taken back")
		})
	}
}

// A Stremio link is meant for one playback. It may start one for a day; what
// runs under it goes on without an end, and only that.
func TestAStremioLinkEndsForStartingOnly(t *testing.T) {
	for kind, piece := range map[string]string{"channel": "relay/0.ts", "film": "base/00000.ts"} {
		t.Run(kind, func(t *testing.T) {
			world := newLinkWorld(t, "stremio")
			here, there := world.servers[0], world.servers[1]
			entry := world.link(t, kind, 0)
			segment := entry[:strings.LastIndex(entry, "/")+1] + piece
			here.want("start", entry, 200)
			world.now = world.now.Add(70 * time.Minute)
			here.want("minute 70", segment, 200)
			here.forget()
			here.want("minute 70, after a pause that ended the playback", entry, 200)
			there.want("minute 70, on the other server", entry, 200)

			world.now = world.now.Add(30 * time.Hour)
			here.want("next day, still watching", entry, 200)
			here.want("next day, piece", segment, 200)
			world.limited.Store(true)
			here.want("next day, viewer may not play now", segment, 404)
			world.limited.Store(false)
			world.grants.revoked.Store(true)
			here.want("next day, credential taken back", segment, 404)
			world.grants.revoked.Store(false)
			here.want("next day, still watching", segment, 200)
			here.forget()
			here.want("next day, a new start", entry, 404)
		})
	}
}

// A phone leaves the house in the middle of a channel or an HLS film. What runs goes on
// from the other network, and the lease of its login goes with it.
func TestAStreamGoesWithItsViewerToAnotherNetwork(t *testing.T) {
	const home, street = "192.0.2.1", "203.0.113.7"
	for _, tc := range []struct {
		surface     frontend.Protocol
		kind, piece string
	}{{"m3u", "list", "relay/0.ts"}, {"xtream", "channel", "relay/0.ts"}, {"stremio", "channel", "relay/0.ts"}, {"stremio", "film", "base/00000.ts"}} {
		t.Run(string(tc.surface)+", "+tc.kind, func(t *testing.T) {
			world := newLinkWorld(t, tc.surface)
			s := world.servers[0]
			s.lazy.remote = func(r *http.Request) bool { return !strings.HasPrefix(r.RemoteAddr, home) }
			away := false
			keeper := mediacheck.Keeper{Down: func() bool { return away }, Alone: func() bool { return true }, Now: func() time.Time { return world.now }, Window: 45 * time.Second}
			from := func(what, ip, path string, code int) {
				t.Helper()
				w, r := httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil)
				r.RemoteAddr = ip + ":1234"
				if play, key := s.broker.Piece(r); !keeper.Serve(s.lazy, w, r, play, key, s.lazy.remote(r)) {
					s.lazy.ServeHTTP(w, r)
				}
				if w.Code != code {
					t.Errorf("%s: status %d, want %d", what, w.Code, code)
				}
			}
			ip := netip.MustParseAddr(home)
			entry := world.linkAt(t, tc.kind, 0, ip)
			segment := entry[:strings.LastIndex(entry, "/")+1] + tc.piece
			from("start", home, entry, 200)
			from("piece at home", home, segment, 200)
			away = true
			from("first piece on the street, the database away", street, segment, 200)
			from("second piece there", street, segment, 200)
			away = false
			from("piece on the street", street, segment, 200)
			from("playlist on the street", street, entry, 200)
			from("next piece", street, segment, 200)
			from("back home", home, segment, 200)
			from("on the street again", street, segment, 200)
			away = true
			from("home while the database is away", home, segment, 200)
			away = false
			from("on the street once more", street, segment, 200)
			if n := s.live.tunes.Load() + s.live.stops.Load(); tc.kind != "film" && n != 1 {
				t.Errorf("the channel was opened and ended %d times", n)
			}
			if tc.surface != "xtream" {
				return
			}
			var peer string
			var leases int
			if err := s.lazy.db.QueryRow(`SELECT COUNT(*),MAX(peer) FROM sessions_xtream_connections`).Scan(&leases, &peer); err != nil || leases != 1 || peer != lazyHash(street) {
				t.Errorf("%d leases, on the street %v, %v", leases, peer == lazyHash(street), err)
			}
		})
	}
}

type answeringLive struct {
	LiveBackend
	answer func() error
}

func (l answeringLive) Allowed(context.Context, *core.Viewer, string) error { return l.answer() }

// The database answers who is asking and then stops, before it says whether the
// film or channel is still allowed. Some checks pass its error on, some only say no.
// What plays goes on with the kept yes; without one the app is told to ask again.
func TestALinkGoesOnWhenALaterQuestionIsNotAnswered(t *testing.T) {
	away := func(context.Context) error { return sql.ErrConnDone }
	there := func(context.Context) error { return nil }
	for kind, piece := range map[string]string{"channel": "relay/0.ts", "film": "base/00000.ts"} {
		for name, fault := range map[string]error{"error": sql.ErrConnDone, "only a no": core.ErrNotFound} {
			t.Run(kind+", "+name, func(t *testing.T) {
				world := newLinkWorld(t, "stremio")
				server, other := world.servers[0], world.servers[1]
				var err error
				no := 0 // this many times, or always if below zero
				answer := func() error {
					if no == 0 {
						return nil
					}
					no--
					return err
				}
				for _, s := range world.servers {
					deps := &s.broker.deps
					deps.Live = answeringLive{deps.Live, answer}
					title := deps.MediaLookup
					deps.MediaLookup = func(ctx context.Context, v *core.Viewer, d core.Device, key core.RatingKey) (*core.Title, error) {
						if err := answer(); err != nil {
							return nil, err
						}
						return title(ctx, v, d, key)
					}
				}
				keeper := mediacheck.Keeper{Down: func() bool { return false }, Alone: func() bool { return false }, Now: func() time.Time { return world.now }, Window: 45 * time.Second, Reach: there}
				read := func(what string, s *linkServer, path string, code int) {
					t.Helper()
					w, r := httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil)
					if play, key := s.broker.Piece(r); !keeper.Serve(s.lazy, w, r, play, key, false) {
						s.lazy.ServeHTTP(w, r)
					}
					if w.Code != code || (code == 503) != (w.Header().Get("Retry-After") != "") {
						t.Fatalf("%s: status %d, want %d, Retry-After %q", what, w.Code, code, w.Header().Get("Retry-After"))
					}
				}
				entry := world.link(t, kind, 0)
				segment := entry[:strings.LastIndex(entry, "/")+1] + piece
				read("start", server, entry, 200)
				read("first piece", server, segment, 200)

				err, no, keeper.Reach = fault, -1, away
				read("piece without an answer", server, segment, 200)
				read("playlist without an answer", server, entry, 200)
				world.now = world.now.Add(45 * time.Second)
				read("piece, the kept yes is too old", server, segment, 503)
				if fault == sql.ErrConnDone {
					read("start without an answer", other, entry, 503)
				}
				no, keeper.Reach = 0, there
				read("the database is back", server, segment, 200)
				no = 1
				read("one read failed", server, segment, 200)
				read("the next piece", server, segment, 200)

				err, no = core.ErrNotFound, -1
				read("a real no", server, segment, 404)
				err, keeper.Reach = fault, away
				read("without an answer after a real no", server, segment, 503)
			})
		}
	}
}

// A player that hangs up while the database hangs leaves its question behind. What that
// one still finds out is no longer looked at (run with -race).
func TestAPlayerHangsUpWhileTheDatabaseHangs(t *testing.T) {
	world := newLinkWorld(t, "stremio")
	server := world.servers[0]
	deps := &server.broker.deps
	title := deps.MediaLookup
	hangs, asked, answer := false, make(chan struct{}, 1), make(chan struct{})
	deps.MediaLookup = func(ctx context.Context, v *core.Viewer, d core.Device, key core.RatingKey) (*core.Title, error) {
		if hangs {
			asked <- struct{}{}
			<-answer
		}
		return title(ctx, v, d, key)
	}
	keeper := mediacheck.Keeper{Down: func() bool { return false }, Alone: func() bool { return false }, Now: func() time.Time { return world.now },
		Window: 45 * time.Second, Patience: time.Hour, Reach: func(context.Context) error { return nil }}
	read := func(ctx context.Context, path string) *httptest.ResponseRecorder {
		w, r := httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
		if play, key := server.broker.Piece(r); !keeper.Serve(server.lazy, w, r, play, key, false) {
			server.lazy.ServeHTTP(w, r)
		}
		return w
	}
	entry := world.link(t, "film", 0)
	segment := entry[:strings.LastIndex(entry, "/")+1] + "base/00000.ts"
	for _, path := range []string{entry, segment} {
		if w := read(t.Context(), path); w.Code != http.StatusOK {
			t.Fatalf("got %d: %s", w.Code, w.Body)
		}
	}
	hangs = true
	ctx, hangUp := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); read(ctx, segment) }()
	<-asked
	hangUp()
	close(answer)
	<-done
	hangs = false
	if w := read(t.Context(), segment); w.Code != http.StatusOK {
		t.Fatalf("the next piece got %d", w.Code)
	}
}
