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

// rankedCopies opens the first copy the plan's own check accepts, as playback does.
type rankedCopies struct {
	*fakePlayback
	copies []core.PlaySession
	opened string
}

func (p *rankedCopies) PrepareSurface(ctx context.Context, v *core.User, key core.RatingKey, caps core.ClientCaps, _ string, _ bool) (*core.PlaySession, error) {
	selection, _ := core.PlaybackSourceDecision(ctx)
	var refused error
	for _, c := range p.copies {
		ps := c
		if selection.CheckVideoCopy != nil {
			if refused = selection.CheckVideoCopy(ctx, &ps); refused != nil {
				continue
			}
		}
		ps.UserID, ps.ClientID, ps.Client, ps.Key = v.ID, caps.ClientID, caps, key
		p.mu.Lock()
		p.sessions[ps.ID], p.opened = &ps, ps.ID
		p.mu.Unlock()
		return &ps, nil
	}
	return nil, refused
}

// A track named by its place holds the source it was found in.
func (p *rankedCopies) PinSourceRevision(context.Context, string, string) error { return nil }
func (p *rankedCopies) UnpinSourceRevision(string)                              {}

// Jellyfin for Android TV can name an audio track after an earlier play. With video
// conversion off, Auto must pass over a copy the device cannot show then too.
func TestAutoPassesOverAnUnplayableCopyWhenTheAppNamesATrack(t *testing.T) {
	audio := core.StreamInfo{Index: 1, Type: "audio", Codec: "ac3", Language: "eng", Channels: 6}
	image := core.StreamInfo{Index: 2, Type: "subtitle", Codec: "hdmv_pgs_subtitle", Language: "eng"}
	copyOf := func(id, codec, container string) core.PlaySession {
		return core.PlaySession{ID: id, Source: &revisionSource{Reader: bytes.NewReader(nil), id: id, name: id, size: 100}, Resolution: &core.Resolution{Release: core.Release{ID: id}}, Info: core.MediaInfo{Container: container, Duration: time.Hour,
			Streams: []core.StreamInfo{{Index: 0, Type: "video", Codec: codec, Width: 1920, Height: 1080}, audio, image}}}
	}
	disc, web := copyOf("vc1-disc", "vc1", "mpegts"), copyOf("hevc-web", "hevc", "mkv")
	for _, tc := range []struct {
		name    string
		copies  []core.PlaySession
		intent  frontend.PlayIntent
		opens   string
		refused bool
	}{
		{"no track", []core.PlaySession{disc, web}, frontend.PlayIntent{Options: core.DecideOptions{AudioStream: -1, SubtitleStream: -1}}, "hevc-web", false},
		{"an audio track", []core.PlaySession{disc, web}, frontend.PlayIntent{AudioSet: true, Options: core.DecideOptions{AudioStream: 1, SubtitleStream: -1}}, "hevc-web", false},
		{"an audio track of another file", []core.PlaySession{disc, web}, frontend.PlayIntent{AudioSet: true, Options: core.DecideOptions{AudioStream: 7, SubtitleStream: -1}}, "hevc-web", false},
		{"an audio track by its place", []core.PlaySession{disc, web}, frontend.PlayIntent{AudioOrdinal: intPtr(0), Options: core.DecideOptions{AudioStream: -1, SubtitleStream: -1}}, "hevc-web", false},
		// Drawing it needs the conversion that is off: the plan refuses the subtitle.
		{"a picture subtitle", []core.PlaySession{disc, web}, frontend.PlayIntent{SubtitleSet: true, Options: core.DecideOptions{AudioStream: -1, SubtitleStream: 2}}, "hevc-web", true},
		{"nothing else to play", []core.PlaySession{disc}, frontend.PlayIntent{AudioSet: true, Options: core.DecideOptions{AudioStream: 1, SubtitleStream: -1}}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
			bus := NewEventBus(nil, active)
			defer bus.Close()
			playback := &rankedCopies{fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 2}, copies: tc.copies}
			b, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy, Events: bus, Transcoder: profileTranscoder{}, Progress: &fakeProgress{}, ActiveViewer: active,
				Playback:            playback,
				CanPlay:             func(*core.Viewer, bool, time.Time) bool { return true },
				BitrateLimit:        func(*core.Viewer) int { return 0 },
				OnTimeline:          func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
				VideoTranscodingOff: func() bool { return true },
				Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
					return &core.Title{Key: key}, nil
				}})
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close(context.Background())
			intent := tc.intent
			intent.ViewerPlay, intent.Options.DirectPlay, intent.Options.DirectStream = true, true, true
			plan, err := b.Plan(ctx, frontend.PlanRequest{Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "tv"}, Protocol: "jellyfin", Item: core.MovieKey(1), Intent: intent,
				Caps: core.ClientCaps{ClientID: "tv", Containers: []string{"mkv", "mpegts"}, HLSContainers: []string{"mpegts", "fmp4"}, VideoCodecs: []string{"h264", "hevc"}, AudioCodecs: []string{"aac", "ac3"}}})
			if playback.opened != tc.opens {
				t.Errorf("opened %q, want %q", playback.opened, tc.opens)
			}
			if tc.refused != errors.Is(err, core.ErrVideoTranscodingDisabled) || !tc.refused && (err != nil || plan.ReleaseID != tc.opens) {
				t.Errorf("plan of %q: %v; want the conversion refused: %t", plan.ReleaseID, err, tc.refused)
			}
		})
	}
}
