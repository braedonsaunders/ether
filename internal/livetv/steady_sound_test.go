package livetv

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// Steady makes AAC in stereo. An Apple TV that plays AC-3 5.1 does not get over that within
// a programme, so a channel it watches keeps to the relay. With AAC stereo, and for other
// players, the hand-off happens as before.
func TestNoSteadyHandOffChangesTheSoundOfAnAppleTV(t *testing.T) {
	apple := core.ClientCaps{Protocol: "plex", Product: "Plex for Apple TV", Platform: "tvOS"}
	for _, tc := range []struct {
		name   string
		caps   core.ClientCaps
		sound  audioFormat
		handed bool
	}{
		{"AC-3 5.1", apple, audioFormat{codec: "ac3", rate: 48000, channels: 6}, false},
		{"AAC 5.1", apple, audioFormat{codec: "aac", rate: 48000, channels: 6}, false},
		{"AAC stereo", apple, audioFormat{codec: "aac", rate: 48000, channels: 2}, true},
		{"another player with AC-3", core.ClientCaps{}, audioFormat{codec: "ac3", rate: 48000, channels: 6}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, direct := directHandoffSession(t)
			info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1280, Height: 720}, {Type: "audio", Codec: "ac3"}}}
			p := s.newRelayProducer(direct, info, tc.caps, core.Decision{Container: transcode.ContainerMPEGTS, VideoCopy: true, AudioCopy: true}, 2*time.Second)
			p.tl.window = []*ownedSegment{{ext: "ts", dur: 2 * time.Second}}
			p.tl.format.audio = []audioFormat{tc.sound}
			ctx, cancel := context.WithCancel(direct.ctx)
			t.Cleanup(cancel)
			p.wantSteady(ctx, "stall")
			p.mu.Lock()
			handed := p.steadyBusy || p.steady != nil || p.steadyReady != nil
			p.mu.Unlock()
			if handed != tc.handed {
				t.Errorf("handed off %t, want %t", handed, tc.handed)
			}
		})
	}
}
