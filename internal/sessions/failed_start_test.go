package sessions

import (
	"bytes"
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

var startupApps = []struct {
	protocol frontend.Protocol
	product  string
}{
	{"plex", "Plex for Amazon FireTV"},
	{"plex", "Plex for Apple TV"},
	{"plex", "Plex for Apple TV 4K"},
	{"jellyfin", "Jellyfin"},
	{"emby", "Emby"},
	{"vela", "Vela"},
}

// What v0.4.2 wrote down about a failed start changes no later start.
func TestAFailedStartWrittenDownBeforeChangesNoStart(t *testing.T) {
	for _, app := range startupApps {
		t.Run(app.product, func(t *testing.T) {
			ctx := t.Context()
			b := &Broker{deps: BrokerDeps{Now: time.Now, DB: store.OpenTest(t)}}
			ps := failedStartFilm()
			req := failedStartRequest(app.protocol, app.product, ps)
			b.storePlayCaps(ctx, 7, app.protocol, req.Device.ID, req.Caps)
			if _, err := b.deps.DB.ExecContext(ctx, `UPDATE sessions_play_caps SET failed_video=?`,
				`{"`+startupFailurePrefix(ps)+`hevc":{"height":720,"at":`+strconv.FormatInt(time.Now().UnixMilli(), 10)+`}}`); err != nil {
				t.Fatal(err)
			}
			if b.applyStartupRecovery(&req, ps, ps.Info, core.Decision{Kind: core.DecisionDirectPlay}, nil) {
				t.Fatalf("an earlier start took the picture from this one: height %d, HDR %v", req.Caps.MaxHeight, req.Caps.HDR10)
			}
		})
	}
}

// An app that drops direct play while its start still runs could not show the
// file: its next try in that play is H.264 without HDR. One that only asks for
// a smaller bitrate or picture gets that, in the codec and with the HDR it can
// show: the viewer can have picked it.
func TestOnlyADroppedWayOfPlayingIsAFailedStart(t *testing.T) {
	for _, app := range startupApps {
		for _, tc := range []struct {
			name  string
			next  core.DecideOptions
			fails bool
		}{
			{"drops direct play", core.DecideOptions{DirectStream: true}, true},
			{"smaller bitrate", core.DecideOptions{DirectPlay: true, DirectStream: true, MaxBitrateKbps: 20000}, false},
			{"smaller picture", core.DecideOptions{DirectPlay: true, DirectStream: true, MaxHeight: 1080}, false},
		} {
			t.Run(app.product+"/"+tc.name, func(t *testing.T) {
				ps := failedStartFilm()
				ps.BytesServed = 1024
				ps.Experience = &core.PlayExperience{Requested: true}
				req := failedStartRequest(app.protocol, app.product, ps)
				first := &brokerSession{public: frontend.Session{ID: "first", Protocol: app.protocol, Item: ps.Key, ViewerID: 7, Device: req.Device, StartedAt: time.Now()},
					playID: ps.ID, caps: req.Caps, opts: req.Intent.Options, decision: core.Decision{Kind: core.DecisionDirectPlay}}
				b := &Broker{deps: BrokerDeps{Now: time.Now, Playback: &fakePlayback{sessions: map[string]*core.PlaySession{ps.ID: ps}}},
					sessions: map[string]*brokerSession{"first": first}}
				req.Intent.Options = tc.next
				retry := b.noteClientStartupRetry(req, ps, "first")
				simpler := b.applyStartupRecovery(&req, ps, ps.Info, core.Decision{Kind: core.DecisionDirectPlay}, retry)
				if simpler != tc.fails || req.Caps.HDR10 == tc.fails {
					t.Fatalf("simpler picture = %v, HDR = %v; want a failure = %v", simpler, req.Caps.HDR10, tc.fails)
				}
			})
		}
	}
}

// A player's report counts for the next try in the same play. The next press of
// Play begins again with the film as it is.
func TestAReportedFailureEndsWithItsPlay(t *testing.T) {
	ctx := t.Context()
	film := failedStartFilm()
	playback := &qualityFixturePlayback{
		consumerHLSPlayback: &consumerHLSPlayback{
			fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 2},
			source:       &revisionSource{Reader: bytes.NewReader(make([]byte, 1024)), id: "release", name: "film.mkv", size: 1024},
		},
		info: film.Info,
	}
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	bus := NewEventBus(nil, active)
	defer bus.Close()
	b, err := NewBroker(BrokerDeps{
		DB: store.OpenTest(t), SurfacePolicy: testSessionPolicy, Playback: playback,
		Transcoder: &fakeMediaTranscoder{sessions: map[string]*fakeMediaSession{}}, Events: bus,
		ActiveViewer: active, Progress: &fakeProgress{},
		CanPlay:      func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit: func(*core.Viewer) int { return 0 },
		OnTimeline:   func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: key}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(context.Background())
	req := failedStartRequest("vela", "Vela", film)
	access := frontend.SessionAccess{Viewer: req.Viewer, Device: req.Device, Protocol: "vela"}
	press := func() (string, core.Decision) {
		t.Helper()
		plan, err := b.Plan(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		session, err := b.Open(ctx, frontend.OpenRequest{Viewer: req.Viewer, Device: req.Device, Protocol: "vela", PlanID: plan.ID})
		if err != nil {
			t.Fatal(err)
		}
		return session.ID, plan.Decision
	}
	id, first := press()
	if first.StartupAVC {
		t.Fatalf("the first press is already limited: %+v", first)
	}
	if err := b.Report(ctx, access, id, frontend.Timeline{State: "buffering", DecoderError: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.StartStream(ctx, access, id, frontend.StreamRequest{Format: frontend.StreamHLS, StartupRetry: true}); err != nil {
		t.Fatalf("the play did not go on after the report: %v", err)
	}
	b.mu.Lock()
	simpler := b.sessions[id].caps.StartupAVC
	b.mu.Unlock()
	if !simpler {
		t.Fatal("the next try in the same play is as the one that failed")
	}
	if err := b.Report(ctx, access, id, frontend.Timeline{State: "stopped"}); err != nil {
		t.Fatal(err)
	}
	if _, second := press(); second.StartupAVC || second.Kind != first.Kind {
		t.Fatalf("the next press of Play is still held to the failure: %+v, first %+v", second, first)
	}
}

// When Ether itself could not make the picture, the app's next request within the
// play gets a simpler one. The next press of Play begins again with the whole.
func TestAFailedEncoderCountsForItsPlayAlone(t *testing.T) {
	for _, app := range startupApps {
		t.Run(app.product, func(t *testing.T) {
			decision := core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", MaxHeight: 2160}
			ps := failedStartFilm()
			ps.DeliveryDecision = &decision
			req := failedStartRequest(app.protocol, app.product, ps)
			play := func(id string) *brokerSession {
				return &brokerSession{public: frontend.Session{ID: id, Protocol: app.protocol, Item: ps.Key, ViewerID: 7, Device: req.Device, StartedAt: time.Now()},
					playID: ps.ID, caps: req.Caps, opts: req.Intent.Options, decision: decision}
			}
			playback := &fakePlayback{sessions: map[string]*core.PlaySession{ps.ID: ps}}
			b := &Broker{deps: BrokerDeps{Now: time.Now, Playback: playback}, sessions: map[string]*brokerSession{"first": play("first")}}
			simpler := func(id string) bool {
				next := req
				return b.applyStartupRecovery(&next, ps, ps.Info, decision, b.noteClientStartupRetry(next, ps, id))
			}
			b.NoteEncoderStartupFailure(t.Context(), "first", playback.InputURL("previous-source"))
			if simpler("first") {
				t.Fatal("the failure of a file that is no longer played counts")
			}
			b.NoteEncoderStartupFailure(t.Context(), "first", playback.InputURL(ps.ID))
			for range 2 { // Plex asks twice within one start.
				if !simpler("first") {
					t.Fatal("the play is not led to a simpler picture")
				}
			}
			if b.sessions["second"] = play("second"); simpler("second") || simpler("") {
				t.Fatal("the next press of Play is held to the failure of the first")
			}
			ps.Experience = &core.PlayExperience{Pictured: true}
			if simpler("first") {
				t.Fatal("the failure outlives the first picture")
			}
		})
	}
}

// A play whose copied picture and then its 1080p conversion fail goes on to 720p
// and not back to the picture that failed first.
func TestAPlayRemembersEachOfItsFailures(t *testing.T) {
	for _, app := range startupApps {
		t.Run(app.product, func(t *testing.T) {
			copied := core.Decision{Kind: core.DecisionRemux, VideoCopy: true}
			ps := failedStartFilm()
			req := failedStartRequest(app.protocol, app.product, ps)
			playback := &fakePlayback{sessions: map[string]*core.PlaySession{ps.ID: ps}}
			b := &Broker{deps: BrokerDeps{Now: time.Now, Playback: playback}, sessions: map[string]*brokerSession{"first": {
				public: frontend.Session{ID: "first", Protocol: app.protocol, Item: ps.Key, ViewerID: 7, Device: req.Device, StartedAt: time.Now()},
				playID: ps.ID, caps: req.Caps, opts: req.Intent.Options, decision: copied}}}
			for i, tc := range []struct {
				fails  core.Decision
				height int
			}{
				{copied, 1080},
				{core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", MaxHeight: 1080}, 720},
				{copied, 720}, // told once more
			} {
				ps.DeliveryDecision = &tc.fails
				b.NoteEncoderStartupFailure(t.Context(), "first", playback.InputURL(ps.ID))
				for _, decision := range []core.Decision{{Kind: core.DecisionDirectPlay}, copied} {
					next := req // the app asks anew, with all it can play
					simpler := b.applyStartupRecovery(&next, ps, ps.Info, decision, b.noteClientStartupRetry(next, ps, "first"))
					if !simpler || next.Caps.MaxHeight != tc.height || !next.Caps.StartupAVC {
						t.Errorf("after failure %d: simpler %v, height %d, want %d", i+1, simpler, next.Caps.MaxHeight, tc.height)
					}
				}
			}
			kept := 0
			for f := b.sessions["first"].startupRetryFailure; f != nil; f = f.before {
				kept++
			}
			if kept != 2 {
				t.Errorf("%d failures kept, want the two different ones", kept)
			}
		})
	}
}

func failedStartFilm() *core.PlaySession {
	return &core.PlaySession{ID: "play", Key: core.MovieKey(7),
		Source: &revisionSource{id: "release", name: "film.mkv", size: 1024},
		Info: core.MediaInfo{Container: "mkv", BitrateKbps: 60000, Duration: time.Hour, Streams: []core.StreamInfo{
			{Type: "video", Codec: "hevc", Width: 3840, Height: 2160},
			{Type: "audio", Codec: "aac", Index: 1, Channels: 2},
		}}}
}

func failedStartRequest(protocol frontend.Protocol, product string, ps *core.PlaySession) frontend.PlanRequest {
	return frontend.PlanRequest{Protocol: protocol, Viewer: &core.Viewer{ID: 7}, Device: core.Device{ID: "tv"}, Item: ps.Key,
		Caps:   core.ClientCaps{Product: product, Version: "1", MaxHeight: 2160, HDR10: true, VideoCodecs: []string{"h264", "hevc"}},
		Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true, DirectStream: true}}}
}
