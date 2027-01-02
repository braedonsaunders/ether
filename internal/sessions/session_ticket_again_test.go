package sessions

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/handles/capability"
	"github.com/braedonsaunders/ether/internal/store"
)

// On a cluster a start saves its ticket before anything else, named after the
// play and the app's session. Plex Web asks for both again when a start fails,
// so the ticket of the first try is still there.
func TestClusterStartFindsItsOwnTicketAgain(t *testing.T) {
	const playID, sessionID = "one-play", "client-encoder-id"
	viewer := &core.Viewer{ID: 7}
	device := core.Device{ID: "browser"}
	item := core.MovieKey(42)
	caps := core.ClientCaps{ClientID: device.ID, Protocol: "plex"}

	type app struct {
		db   *sql.DB
		b    *Broker
		plan func() string
		open func(planID string) error
	}
	newApp := func(t *testing.T) app {
		ctx := context.Background()
		db := store.OpenTest(t)
		source := &core.PlaySession{
			ID: playID, UserID: viewer.ID, ClientID: device.ID, Client: caps, Key: item,
			Source:     fallbackTestSource{releaseID: "release", revision: "revision"},
			Resolution: &core.Resolution{Title: item, Release: core.Release{ID: "release"}, HealthVerified: true},
			StartedAt:  time.Now(),
			Info: core.MediaInfo{
				Container: "mkv", Duration: time.Hour,
				Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}, {Type: "audio", Codec: "aac"}},
			},
		}
		playback := &fakePlayback{sessions: map[string]*core.PlaySession{playID: source}, limit: 1}
		active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
		bus := clusterbus.NewHub().Node("node")
		events := NewEventBus(bus, active)
		t.Cleanup(events.Close)
		b, err := NewBroker(BrokerDeps{
			SurfacePolicy: testSessionPolicy, DB: db, Cluster: bus, Events: events,
			Playback: playback, Transcoder: remuxBrokerTranscoder{}, Progress: &fakeProgress{}, ActiveViewer: active,
			CanPlay:      func(*core.Viewer, bool, time.Time) bool { return true },
			BitrateLimit: func(*core.Viewer) int { return 0 },
			OnTimeline:   func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
			Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
				return &core.Title{Key: k, Type: core.TypeMovie}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { b.Close(ctx) })
		ctx = WithPlanAdmission(ctx, func(ctx context.Context) (PlanAdmission, error) {
			ps, err := playback.Prepare(ctx, viewer, item, caps)
			return PlanAdmission{Source: ps, Protocol: core.ProtocolHLS}, err
		})
		return app{db: db, b: b,
			plan: func() string {
				t.Helper()
				plan, err := b.Plan(ctx, frontend.PlanRequest{
					Viewer: viewer, Device: device, Protocol: "plex", Item: item, Caps: caps,
					Intent: frontend.PlayIntent{ClientSessionID: sessionID, PlaybackID: "player", Options: core.DecideOptions{DirectStream: true}},
				})
				if err != nil {
					t.Fatal(err)
				}
				return plan.ID
			},
			open: func(planID string) error {
				_, err := b.Open(ctx, frontend.OpenRequest{Viewer: viewer, Device: device, Protocol: "plex", PlanID: planID})
				return err
			},
		}
	}
	plays := func(t *testing.T, a app) {
		t.Helper()
		if err := a.open(a.plan()); err != nil {
			t.Fatalf("the app asked again and was refused: %v", err)
		}
		if id, ok := a.b.PlexSessionSource(sessionID); !ok || id != playID {
			t.Fatalf("source = %q (found %t), want %q", id, ok, playID)
		}
		var n int
		if err := a.db.QueryRow(`SELECT COUNT(*) FROM capability_headers WHERE namespace=?`, brokerTransferNamespace).Scan(&n); err != nil || n != 1 {
			t.Fatalf("tickets = %d, want 1 (error %v)", n, err)
		}
	}

	t.Run("the database saved the ticket and its answer was lost", func(t *testing.T) {
		a := newApp(t)
		beforeTransferCommit = func(tx *sql.Tx) error { return tx.Commit() }
		t.Cleanup(func() { beforeTransferCommit = nil })
		if err := a.open(a.plan()); !errors.Is(err, errTransferCommitUnknown) {
			t.Fatalf("first start = %v, want an unknown outcome", err)
		}
		beforeTransferCommit = nil
		plays(t, a)
	})

	t.Run("the start failed after its ticket was saved", func(t *testing.T) {
		a := newApp(t)
		a.plan() // Plex Web's decision holds the source while its start fails.
		start := a.plan()
		rename := func(from, to string) {
			t.Helper()
			if _, err := a.db.Exec(`ALTER TABLE ` + from + ` RENAME TO ` + to); err != nil {
				t.Fatal(err)
			}
		}
		rename("plex_sessions", "plex_sessions_away")
		if err := a.open(start); err == nil {
			t.Fatal("the start went through without its session row")
		}
		rename("plex_sessions_away", "plex_sessions")
		plays(t, a)
	})

	t.Run("an expired ticket of its own is replaced", func(t *testing.T) {
		a := newApp(t)
		h := a.b.newSessionBarrier(viewer.ID, "plex", device.ID, playID, sessionID)
		saveTicket(t, a.db, h, 1)
		plays(t, a)
	})

	t.Run("another viewer's ticket stays theirs", func(t *testing.T) {
		a := newApp(t)
		h := a.b.newSessionBarrier(viewer.ID+1, "plex", device.ID, playID, sessionID)
		saveTicket(t, a.db, h, h.ExpiresMillis)
		if err := a.open(a.plan()); err == nil {
			t.Fatal("a start took another viewer's ticket")
		}
		var owner, expires int64
		if err := a.db.QueryRow(`SELECT viewer_id, expires FROM capability_headers WHERE namespace=? AND digest=?`, h.Namespace, h.Digest).Scan(&owner, &expires); err != nil {
			t.Fatal(err)
		}
		if owner != viewer.ID+1 || expires != h.ExpiresMillis {
			t.Fatalf("ticket = viewer %d until %d, want viewer %d until %d", owner, expires, viewer.ID+1, h.ExpiresMillis)
		}
	})
}

func saveTicket(t *testing.T, db *sql.DB, h capability.Header, expires int64) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO capability_headers(namespace,digest,shard,viewer_id,surface,device_id,expires) VALUES(?,?,?,?,?,?,?)`,
		h.Namespace, h.Digest, h.ViewerID%capability.HeaderShardCount, h.ViewerID, h.Surface, h.DeviceID, expires); err != nil {
		t.Fatal(err)
	}
}
