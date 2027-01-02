package app

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/store"
)

type heartbeatRuntime struct {
	privatePlayback
	*operabilityTranscoder
	mode    string
	local   *operabilityTranscoder
	playID  string
	pending string
	checked chan struct{}
}

func (r *heartbeatRuntime) Supports(core.HLSRequest) bool {
	return r.mode != "unsupported" && r.mode != "index"
}
func (r *heartbeatRuntime) Allocated(id string) bool {
	_, ok := r.Session(id)
	return ok
}
func (r *heartbeatRuntime) OwnsPublicSession(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pending == id || r.live[id] != nil
}
func (r *heartbeatRuntime) AbandonForLocalFallback(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pending == id {
		r.pending = ""
	}
}
func (r *heartbeatRuntime) StartDistributedHLS(ctx context.Context, _ int64, playID, _ string, q core.HLSRequest) (core.HLSSession, error) {
	r.mu.Lock()
	r.playID = playID
	if r.mode == "fallback" {
		r.pending = q.SessionID
		r.mu.Unlock()
		return nil, core.ErrNotAvailable
	}
	r.mu.Unlock()
	return r.StartHLS(ctx, q)
}
func (r *heartbeatRuntime) OwnsPlexExecution(id, playID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	owned := r.live[id] != nil && r.playID == playID
	if _, local := r.local.Session(id); owned || local || r.mode == "index" {
		select {
		case r.checked <- struct{}{}:
		default:
		}
	}
	return owned
}

type heartbeatPlayback struct {
	*activityPlayback
	stopped chan struct{}
}

func (p *heartbeatPlayback) Stop(id string) {
	p.activityPlayback.Stop(id)
	select {
	case p.stopped <- struct{}{}:
	default:
	}
}

// As in TestPlexBrokerAdoptsSameReleaseAcrossNodes, the decision moves
// between brokers. Here the first one is already feeding a conversion.
func TestPlexBrokerAdoptsSameReleaseAcrossNodesAutomatic(t *testing.T) {
	for _, mode := range []string{"distributed", "unsupported", "fallback"} {
		t.Run(mode, func(t *testing.T) { checkPlexHeartbeat(t, mode) })
	}
}

type heartbeatIndexInput struct {
	fakeInputLease
	wait    func()
	drained func(error)
	once    sync.Once
}

func (in *heartbeatIndexInput) ClaimInput(drained func(error)) error {
	in.drained = drained
	return nil
}

func (in *heartbeatIndexInput) SealInput() { in.once.Do(func() { in.drained(nil) }) }

func (in *heartbeatIndexInput) AwaitInputKeyframes(context.Context, string) []core.KeyframePoint {
	if wait := in.wait; wait != nil {
		in.wait = nil
		wait()
	}
	return []core.KeyframePoint{{Offset: 1}, {Offset: 100, Time: 4 * time.Second}, {Offset: 200, Time: 8 * time.Second}}
}

func TestPlexBrokerAdoptsDuringMKVIndexWait(t *testing.T) {
	checkPlexHeartbeat(t, "index")
}

func checkPlexHeartbeat(t *testing.T, mode string) {
	ctx := context.Background()
	db, hub := store.OpenTest(t), clusterbus.NewHub()
	viewer, device := &core.Viewer{ID: 7}, core.Device{ID: "living-room"}
	item := core.MovieKey(42)
	caps := core.ClientCaps{ClientID: device.ID, Protocol: "plex"}
	const id = "client-encoder-id"
	active := func(context.Context, int64) (*core.Viewer, error) { return viewer, nil }
	open := func(node string) (*sessions.Broker, *heartbeatPlayback, *heartbeatRuntime) {
		t.Helper()
		bus := hub.Node(node)
		events := sessions.NewEventBus(bus, active)
		t.Cleanup(events.Close)
		rt := &heartbeatRuntime{
			operabilityTranscoder: &operabilityTranscoder{max: 1},
			local:                 &operabilityTranscoder{max: 1},
			mode:                  mode,
			checked:               make(chan struct{}, 1),
		}
		info, _ := rt.Probe(ctx, "")
		source := &core.PlaySession{
			ID: node, UserID: viewer.ID, ClientID: device.ID, Client: caps, Key: item, Info: *info, StartedAt: time.Now(),
			Source:     &operabilitySource{id: "shared-release", body: []byte("movie")},
			Resolution: &core.Resolution{Title: item, Release: core.Release{ID: "shared-release"}, HealthVerified: true},
		}
		p := &heartbeatPlayback{&activityPlayback{entries: map[string]*core.PlaySession{node: source}}, make(chan struct{}, 1)}
		var tc core.Transcoder = rt.local
		if mode == "index" && node == "first" {
			tc = newTestTranscodeManagerForNodeControl(t, false)
		}
		b, err := sessions.NewBroker(sessions.BrokerDeps{
			SurfacePolicy: sessionPolicy, DB: db, Cluster: bus, Events: events, ActiveViewer: active,
			Playback: p, Transcoder: tc, Progress: activityProgress{},
			DistributedHLS: &autoDistributedHLS{p: &deploymentRuntime{playback: rt, autoManaged: true}},
			CanPlay:        func(*core.Viewer, bool, time.Time) bool { return true },
			BitrateLimit:   func(*core.Viewer) int { return 0 },
			OnTimeline:     func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
			Lookup: func(context.Context, *core.Viewer, core.Device, core.RatingKey) (*core.Title, error) {
				return &core.Title{Key: item, Type: core.TypeMovie}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { b.Close(ctx) })
		admit := sessions.WithPlanAdmission(ctx, func(context.Context) (sessions.PlanAdmission, error) {
			return sessions.PlanAdmission{Source: source, Protocol: core.ProtocolHLS}, nil
		})
		plan, err := b.Plan(admit, frontend.PlanRequest{
			Viewer: viewer, Device: device, Protocol: "plex", Item: item, Caps: caps,
			Intent: frontend.PlayIntent{ClientSessionID: id, PlaybackID: "player"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.Open(admit, frontend.OpenRequest{Viewer: viewer, Device: device, Protocol: "plex", PlanID: plan.ID}); err != nil {
			t.Fatal(err)
		}
		return b, p, rt
	}
	a, p, rt := open("first")
	kick := func() {
		if err := hub.Node("second").Publish(ctx, "sessions:ownership-changed", nil); err != nil {
			t.Fatal(err)
		}
	}
	if mode == "index" {
		// The manager has claimed the public ID but has not published
		// a session yet. Run the peer decision inside that exact window.
		var peer *heartbeatRuntime
		input := &heartbeatIndexInput{wait: func() {
			if _, ok := a.SegmentedHLSSession(id); ok {
				t.Fatal("encoder already published during index wait")
			}
			_, _, peer = open("second")
			for range 3 {
				kick()
				select {
				case <-p.stopped:
					t.Error("heartbeat retired the source during the index wait")
					return
				case <-rt.checked:
				case <-t.Context().Done():
					t.Fatal("heartbeat did not check the pending start")
				}
			}
		}}
		info, _ := rt.Probe(ctx, "")
		info.Container, info.Duration = "mkv", 12*time.Second
		hs, err := a.StartSegmentedHLS(ctx, viewer, "first", id, core.HLSRequest{
			SessionID: id, ReleaseID: "shared-release", ActivitySourceID: "first",
			InputURL: "http://127.0.0.1/input", InputLease: input, Info: *info, LazyStart: true,
			Decision: core.Decision{Kind: core.DecisionRemux, Container: "mkv", VideoCopy: true, AudioCopy: true,
				VideoCodec: "h264", AudioCodec: "aac", AudioStream: 1, SubtitleStream: -1},
		})
		if peer == nil {
			t.Fatalf("start missed the index wait: %v", err)
		}
		if got, ok := a.SegmentedHLSSession(id); err != nil || !ok || got != hs || peer.starts()+peer.local.starts() != 0 {
			t.Fatalf("first start after peer decision: %v, published %t, peer starts %d", err, ok, peer.starts()+peer.local.starts())
		}
		return
	}
	hls, err := a.StartSegmentedHLS(ctx, viewer, "first", id, core.HLSRequest{SessionID: id, ReleaseID: "shared-release", ActivitySourceID: "first"})
	if err != nil {
		t.Fatal(err)
	}
	encoder := rt.operabilityTranscoder
	if mode != "distributed" {
		encoder = rt.local
	}
	if got, ok := encoder.Session(id); !ok || got != hls {
		t.Fatal("conversion started on the wrong encoder")
	}
	b, _, peer := open("second")
	var owner string
	if err := db.QueryRowContext(ctx, "SELECT node_id FROM plex_sessions WHERE id=? AND active=1", id).Scan(&owner); err != nil || owner != "second" {
		t.Fatalf("decision owner = %q, want second (%v)", owner, err)
	}
	// The first signal may already be queued. The next two guarantee
	// a complete heartbeat after the second broker published its row.
	for range 3 {
		kick()
		select {
		case <-p.stopped:
			_, live := encoder.Session(id)
			t.Fatalf("first broker stopped the source (encoder live %t, peer starts %d)", live, peer.starts()+peer.local.starts())
		case <-rt.checked:
		case <-t.Context().Done():
			t.Fatal("heartbeat did not check the execution")
		}
	}
	if got, ok := a.SegmentedHLSSession(id); !ok || got != hls || rt.starts()+rt.local.starts()+peer.starts()+peer.local.starts() != 1 {
		t.Fatal("expected the original conversion and no other start")
	}
	encoder.Stop(id)
	kick()
	select {
	case <-p.stopped:
	case <-t.Context().Done():
		t.Fatal("first broker kept its source after execution ended")
	}
	if got, ok := b.PlexSessionSource(id); !ok || got != "second" {
		t.Fatal("retirement lost the second broker's decision")
	}
}
