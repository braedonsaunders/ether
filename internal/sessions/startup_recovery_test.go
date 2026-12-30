package sessions

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestStartupRecoveryUsesOnlyTheFailedSource(t *testing.T) {
	for _, client := range startupApps {
		t.Run(client.product, func(t *testing.T) {
			b := &Broker{deps: BrokerDeps{Now: time.Now}}
			caps := core.ClientCaps{Product: client.product, MaxHeight: 2160}
			episode := core.EpisodeKey(19, 1, 1)
			info := core.MediaInfo{Container: "mkv", BitrateKbps: 14701, Streams: []core.StreamInfo{
				{Type: "video", Codec: "h264", Width: 1920, Height: 1080},
			}}
			failedSource := &core.PlaySession{ID: "old-play", Key: episode, Info: info,
				Source: &revisionSource{id: "first-release", name: "episode.mkv", size: 1024}}
			failure := &startupRetryFailure{prefix: startupFailurePrefix(failedSource), codec: startupAVCEncode, height: 1080}
			tryRecovery := func(ps *core.PlaySession) (frontend.PlanRequest, bool) {
				req := frontend.PlanRequest{Protocol: client.protocol, Viewer: &core.Viewer{ID: 7}, Device: core.Device{ID: "fire-cube"}, Item: ps.Key, Caps: caps,
					Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectStream: true, Protocol: core.ProtocolHLS}}}
				recovered := b.applyStartupRecovery(&req, ps, ps.Info, core.Decision{Kind: core.DecisionDirectPlay}, failure)
				return req, recovered
			}
			retry := *failedSource
			retry.ID = "new-play"
			if req, recovered := tryRecovery(&retry); !recovered || !req.Caps.StartupAVC ||
				req.Caps.MaxHeight != 720 || req.Caps.MaxBitrateKbps != 4000 {
				t.Fatalf("same source lost its compatibility retry: %+v", req)
			}
			nextEpisode := retry
			nextEpisode.Key = core.EpisodeKey(19, 1, 2)
			replacement := retry
			replacement.Source = &revisionSource{id: "other-release", name: "episode.mkv", size: 2048}
			for _, ps := range []*core.PlaySession{&nextEpisode, &replacement} {
				if req, recovered := tryRecovery(ps); recovered || !req.Intent.Options.DirectStream ||
					req.Caps.MaxHeight != 2160 || req.Caps.MaxBitrateKbps != 0 {
					t.Fatalf("a different source inherited the compatibility retry: %+v", req)
				}
			}
		})
	}
}

func TestPlexFireTVLoaderTransitionDoesNotRecordStartupFailure(t *testing.T) {
	caps := core.ClientCaps{Product: "Plex for Android (TV)", Model: "AFTR"}
	ps := &core.PlaySession{ID: "play", Key: core.EpisodeKey(19, 1, 1), BytesServed: 1024,
		Experience: &core.PlayExperience{Requested: true},
		Info:       core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080}}}}
	device := core.Device{ID: "fire-cube"}
	binding := &brokerSession{
		public: frontend.Session{ID: "plex-session", Protocol: "plex", Item: ps.Key, ViewerID: 7, Device: device, StartedAt: time.Now()},
		playID: ps.ID, caps: caps, opts: core.DecideOptions{DirectPlay: true, DirectStream: true},
		decision: core.Decision{Kind: core.DecisionRemux, VideoCopy: true},
	}
	b := &Broker{deps: BrokerDeps{Now: time.Now, Playback: &fakePlayback{sessions: map[string]*core.PlaySession{ps.ID: ps}}},
		sessions: map[string]*brokerSession{binding.public.ID: binding}}
	start := frontend.PlanRequest{Protocol: "plex", Viewer: &core.Viewer{ID: 7}, Item: ps.Key, Device: device, Caps: caps,
		Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectStream: true}}}
	if got := b.noteClientStartupRetry(start, ps, binding.public.ID); got != nil {
		t.Fatalf("ordinary loader transition counted as a failure: %v", got)
	}

	binding.decision.Kind = core.DecisionDirectPlay
	retry := b.noteClientStartupRetry(start, ps, binding.public.ID)
	if retry == nil || retry.codec != "h264" {
		t.Fatalf("retry after serving a file header lost its failure evidence: %+v", retry)
	}
	ps.StartupMediaServed = true
	if got := b.noteClientStartupRetry(start, ps, binding.public.ID); got != nil {
		t.Fatalf("a narrower request counted as a failure after video delivery: %v", got)
	}
}

func TestStartupRecoveryKeepsAPickedQuality(t *testing.T) {
	b := &Broker{deps: BrokerDeps{Now: time.Now}}
	ps := &core.PlaySession{ID: "play", Info: core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080}}}}
	failure := &startupRetryFailure{prefix: startupFailurePrefix(ps), codec: startupAVCEncode, height: 1080}
	req := frontend.PlanRequest{Viewer: &core.Viewer{ID: 7}, Protocol: "jellyfin", Device: core.Device{ID: "device"}, Item: core.MovieKey(7)}
	req.Intent.Options.UserSelectedQuality = true
	if b.applyStartupRecovery(&req, ps, ps.Info, core.Decision{Kind: core.DecisionDirectPlay}, failure) {
		t.Fatal("a failure overrode explicit playback quality")
	}
	req.Intent.Options.UserSelectedQuality = false
	req.Intent.Options.QualityPinned = true // a routine MediaBrowser bitrate limit
	if !b.applyStartupRecovery(&req, ps, ps.Info, core.Decision{Kind: core.DecisionDirectPlay}, failure) {
		t.Fatal("routine bitrate limit disabled automatic startup recovery")
	}
}

func TestVelaExplicitStartupFailures(t *testing.T) {
	for _, tc := range []struct {
		name  string
		retry bool
		bytes int64
		want  bool
	}{
		{name: "decoder report", want: true},
		{name: "decoder report after a large header", bytes: 5 << 20, want: true},
		{name: "retry after delivery", retry: true, bytes: 1024, want: true},
		{name: "retry before delivery", retry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			info := core.MediaInfo{Container: "mp4", Duration: time.Hour, Streams: []core.StreamInfo{
				{Type: "video", Codec: "h264", Width: 1920, Height: 1080},
				{Type: "audio", Codec: "aac", Index: 1, Channels: 2},
			}}
			playback := &qualityFixturePlayback{
				consumerHLSPlayback: &consumerHLSPlayback{
					fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 2},
					source:       &revisionSource{Reader: bytes.NewReader(make([]byte, 1024)), id: "local:vela", name: "sample.mp4", size: 1024},
				},
				info: info,
			}
			encoder := &fakeMediaTranscoder{sessions: map[string]*fakeMediaSession{}}
			active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
			bus := NewEventBus(nil, active)
			defer bus.Close()
			b, err := NewBroker(BrokerDeps{
				SurfacePolicy: testSessionPolicy, Playback: playback, Transcoder: encoder, Events: bus,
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
			viewer := &core.Viewer{ID: 7}
			device := core.Device{ID: "vela-device"}
			plan, err := b.Plan(ctx, frontend.PlanRequest{Viewer: viewer, Device: device, Protocol: "vela", Item: core.MovieKey(7),
				Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true, DirectStream: true}}})
			if err != nil {
				t.Fatal(err)
			}
			session, err := b.Open(ctx, frontend.OpenRequest{Viewer: viewer, Device: device, Protocol: "vela", PlanID: plan.ID})
			if err != nil {
				t.Fatal(err)
			}
			binding := b.sessions[session.ID]
			ps := playback.sessions[binding.playID]
			ps.BytesServed = tc.bytes
			access := frontend.SessionAccess{Viewer: viewer, Device: device, Protocol: "vela"}
			if tc.retry {
				binding.format = frontend.StreamHLS
				binding.decision = core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true}
				_, err := b.StartStream(ctx, access, session.ID, frontend.StreamRequest{Format: frontend.StreamHLS, StartupRetry: true})
				if !tc.want && !errors.Is(err, core.ErrNotAvailable) {
					t.Fatalf("retry without delivery returned %v", err)
				}
				if recovered := binding.caps.StartupAVC; recovered != tc.want {
					t.Fatalf("the next try is simpler = %v, want %v", recovered, tc.want)
				}
				return
			}
			if err := b.Report(ctx, access, session.ID, frontend.Timeline{State: "buffering", DecoderError: true}); err != nil {
				t.Fatal(err)
			}
			if got := b.keptStartupFailure(binding); got == nil || got.codec != "h264" || got.height != 1080 {
				t.Fatalf("the player's report is not with its play: %+v", got)
			}
		})
	}
}
