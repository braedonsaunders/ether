package sessions

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestNarrowsStartedDelivery(t *testing.T) {
	info := core.MediaInfo{BitrateKbps: 6000, Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 800}}}
	directPlay := core.Decision{Kind: core.DecisionDirectPlay}
	directStream := core.Decision{Kind: core.DecisionRemux, VideoCopy: true}
	encoded := core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", MaxHeight: 720, BitrateKbps: 4000}
	both := core.DecideOptions{DirectPlay: true, DirectStream: true, MaxBitrateKbps: 259800}
	tests := []struct {
		name string
		prev core.DecideOptions
		next core.DecideOptions
		d    core.Decision
		want bool
	}{
		// A Plex decision call offers direct play; the start request for the
		// direct-stream answer drops it, under a cap that moved slightly.
		{"start follows direct stream decision", both, core.DecideOptions{DirectStream: true, MaxBitrateKbps: 257567}, directStream, false},
		{"direct play dropped after direct play", both, core.DecideOptions{DirectStream: true, MaxBitrateKbps: 259800}, directPlay, true},
		{"direct stream dropped after direct stream", both, core.DecideOptions{MaxBitrateKbps: 259800}, directStream, true},
		{"direct stream dropped after encode", both, core.DecideOptions{MaxBitrateKbps: 259800}, encoded, false},
		{"bitrate below copied source", both, core.DecideOptions{DirectPlay: true, DirectStream: true, MaxBitrateKbps: 5000}, directStream, true},
		{"bitrate below encode", both, core.DecideOptions{DirectPlay: true, DirectStream: true, MaxBitrateKbps: 3000}, encoded, true},
		{"bitrate above encode", both, core.DecideOptions{DirectPlay: true, DirectStream: true, MaxBitrateKbps: 5000}, encoded, false},
		{"height below copied source", both, core.DecideOptions{DirectPlay: true, DirectStream: true, MaxBitrateKbps: 259800, MaxHeight: 720}, directStream, true},
		{"height above copied source", both, core.DecideOptions{DirectPlay: true, DirectStream: true, MaxBitrateKbps: 259800, MaxHeight: 1080}, directStream, false},
		{"unchanged", both, both, directStream, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := narrowsStartedDelivery(tt.prev, tt.next, tt.d, info); got != tt.want {
				t.Fatalf("narrowsStartedDelivery = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestReachedDecoder(t *testing.T) {
	offset := int64(1918133)
	waiting := &core.PlaySession{ViewOffset: &offset}
	delivered := &core.PlaySession{ViewOffset: &offset, BytesServed: 484288}
	encoded := core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", MaxHeight: 480}
	tests := []struct {
		name string
		d    core.Decision
		ps   *core.PlaySession
		want bool
	}{
		// The player reported a resume position and stopped while a
		// subtitle burn was still preparing its first segment.
		{"encode with nothing delivered", encoded, waiting, false},
		{"remux with nothing delivered", core.Decision{Kind: core.DecisionRemux, VideoCopy: true}, waiting, false},
		{"encode delivered", encoded, delivered, true},
		{"direct play", core.Decision{Kind: core.DecisionDirectPlay}, waiting, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := reachedDecoder(tt.d, tt.ps); got != tt.want {
				t.Fatalf("reachedDecoder = %v, want %v", got, tt.want)
			}
		})
	}
}
