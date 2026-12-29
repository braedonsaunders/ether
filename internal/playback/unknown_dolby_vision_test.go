package playback

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A second play of a local file starts from the facts of its library, unless they name a
// Dolby Vision without its profile.
func TestLibraryFactsWithoutTheDolbyVisionProfileDoNotPlay(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("r1", 2<<30, time.Hour)}, []string{"r1"})
	for profile, want := range map[int]bool{0: false, 5: true, 8: true} {
		h.m.deps.ExternalMediaInfo = func(*core.Title, core.Release, string) (core.MediaInfo, bool) {
			return core.MediaInfo{Size: 2 << 30, Duration: time.Hour, Container: "mkv", Streams: []core.StreamInfo{
				{Type: "video", Codec: "hevc", Width: 3840, Height: 2160, DolbyVision: true, DolbyVisionProfile: profile}}}, true
		}
		if got := h.m.externalProbeCache(nil, core.Release{ID: "r1"}, 2<<30, "") != nil; got != want {
			t.Errorf("profile %d: taken from the library %t, want %t", profile, got, want)
		}
	}
}
