package transcode

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestKeepTracksInputNamesOnlyWhatTheRunReads(t *testing.T) {
	info := core.MediaInfo{Container: "mp4", Streams: []core.StreamInfo{{Index: 0, Type: "video"}}}
	for i := 1; i <= 12; i++ {
		info.Streams = append(info.Streams, core.StreamInfo{Index: i, Type: "audio"})
	}
	const input = "http://127.0.0.1:1234/src/session/token"
	s := runSpec{Info: info, Decision: core.Decision{AudioStream: 7, SubtitleStream: -1}}
	if got := keepTracksInput(s, input); got != input+"?keepTracks=0%2C7" && got != input+"?keepTracks=0,7" {
		t.Fatalf("got %q", got)
	}
	covered := s
	covered.Info.Streams = append(slices.Clone(info.Streams), core.StreamInfo{Index: 13, Type: "video", Codec: "mjpeg"})
	if got := keepTracksInput(covered, input); got != keepTracksInput(s, input) {
		t.Errorf("cover art changed the kept tracks: %q", got)
	}
	// Another node's input, a changed input and an ordinary file stay as they are.
	for _, other := range []string{"http://127.0.0.1:1234/input/key", input + "?hevcConfig=1", "https://provider.example/film.mp4"} {
		if got := keepTracksInput(s, other); got != other {
			t.Errorf("%q became %q", other, got)
		}
	}
	s.Info.Streams = info.Streams[:5]
	if got := keepTracksInput(s, input); got != input {
		t.Errorf("few tracks: %q", got)
	}
}
