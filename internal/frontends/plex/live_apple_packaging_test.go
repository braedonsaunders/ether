package plex

import (
	"slices"
	"testing"
)

// The enhanced player's film profile can already name Matroska at tune time.
// The Live TV decision and its Part advertise MPEG-TS.
func TestPlexAppleLiveTuneMatchesAdvertisedContainer(t *testing.T) {
	const film = "add-transcode-target(type=videoProfile&context=all&protocol=hls&container=mkv&videoCodec=h264,hevc&audioCodec=aac,eac3)"
	for _, tc := range []struct{ product, platform, profile string }{
		{"Plex for Apple TV", "tvOS", ""},
		{"Plex for Apple TV", "tvOS", film},
		{"Plex", "tvOS", film},
	} {
		pr := &Request{Product: tc.product, Platform: tc.platform, ProfileExtra: tc.profile}
		caps := pr.ClientCaps(0)
		got := liveTuneCaps(caps)
		if !slices.Equal(got.HLSContainers, []string{"mpegts"}) {
			t.Errorf("%s %s: profile %v, live target %v, want mpegts", tc.product, tc.platform, caps.HLSContainers, got.HLSContainers)
		}
		if tc.profile != "" && !slices.Contains(caps.HLSContainers, "mkv") {
			t.Errorf("%s film target lost: %v", tc.product, caps.HLSContainers)
		}
	}
	for _, product := range []string{"Plezy", "Plex Web", "Other"} {
		pr := &Request{Product: product, Platform: "tvOS"}
		caps := pr.ClientCaps(0)
		caps.HLSContainers = []string{"fmp4"}
		if got := liveTuneCaps(caps); !slices.Equal(got.HLSContainers, []string{"fmp4"}) {
			t.Errorf("%s live target %v", product, got.HLSContainers)
		}
	}
}
