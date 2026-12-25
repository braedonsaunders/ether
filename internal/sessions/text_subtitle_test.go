package sessions

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// An image subtitle that the viewer's rules chose becomes the same words as text
// for an app that can't show images. What the viewer chose stays, and so does Off.
func TestPlanPrefersTextOverAnImageSubtitle(t *testing.T) {
	ctx := t.Context()
	info := capHDMP4
	info.Streams = append(append([]core.StreamInfo(nil), info.Streams...),
		core.StreamInfo{Index: 7, Type: "subtitle", Codec: "hdmv_pgs_subtitle", Language: "en"},
		core.StreamInfo{Index: 8, Type: "subtitle", Codec: "subrip", Language: "en"})
	b, _ := capBrokerWithMedia(t, info, 0, false)
	rule := 7
	b.deps.SelectTracks = func(_ context.Context, _ *core.Viewer, _ *core.Title, _ core.MediaInfo, opts core.DecideOptions, _, subtitleSet bool) (core.DecideOptions, error) {
		if !subtitleSet {
			opts.SubtitleStream = rule
		}
		return opts, nil
	}
	for _, tc := range []struct {
		name         string
		rule, chosen int // chosen 0: nothing
		embed        bool
		want         int
	}{
		{"the rules chose the image", 7, 0, false, 8},
		{"the app shows images", 7, 0, true, 7},
		{"the viewer chose the image", 7, 7, false, 7},
		{"the rules say off", -1, 0, false, -1},
	} {
		rule = tc.rule
		caps := core.ClientCaps{Protocol: "jellyfin", Profiles: &core.ClientCapabilityProfiles{Subtitles: []core.ClientSubtitleProfile{{Format: "srt", Method: "External"}}}}
		if tc.embed {
			caps.Profiles.Subtitles = append(caps.Profiles.Subtitles, core.ClientSubtitleProfile{Format: "pgssub", Method: "Embed"})
		}
		req := &frontend.PlanRequest{Viewer: &core.Viewer{ID: 1}, Caps: caps, Intent: frontend.PlayIntent{Options: core.DecideOptions{AudioStream: -1, SubtitleStream: -1}}}
		if tc.chosen != 0 {
			req.Intent.SubtitleSet, req.Intent.Options.SubtitleStream = true, tc.chosen
		}
		if err := b.selectPlanTracks(ctx, req, &core.Title{}, &core.PlaySession{Info: info}); err != nil {
			t.Fatal(err)
		}
		if got := req.Intent.Options.SubtitleStream; got != tc.want {
			t.Errorf("%s: stream %d, want %d", tc.name, got, tc.want)
		}
	}
}
