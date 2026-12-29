package sessions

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
	"github.com/braedonsaunders/ether/internal/store"
)

type linkGrants struct {
	surface string
	revoked atomic.Bool
}

func (g *linkGrants) GrantReference(_ context.Context, surface, _ string) (string, *core.Viewer, error) {
	if surface != g.surface || g.revoked.Load() {
		return "", nil, core.ErrUnauthorized
	}
	return "grant-reference", &core.Viewer{ID: 1}, nil
}

func (g *linkGrants) ValidateGrantReference(ctx context.Context, surface, _ string, _ int64) error {
	_, _, err := g.GrantReference(ctx, surface, "")
	return err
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
	var ids []string
	for _, entry := range s.broker.lazySessions {
		ids = append(ids, entry.id)
	}
	s.broker.mu.Unlock()
	access := frontend.SessionAccess{Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "device"}, Protocol: s.lazy.protocol}
	for _, id := range ids {
		if err := s.broker.Stop(context.Background(), access, id); err != nil {
			s.t.Fatal(err)
		}
	}
}

func (w *linkWorld) link(t *testing.T, kind string, ttl time.Duration) string {
	t.Helper()
	ctx, lazy := context.Background(), w.servers[0].lazy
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
