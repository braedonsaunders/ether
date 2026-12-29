package livetv

import (
	"log/slog"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// A copied 4K HEVC channel, whose target is 11 s, is read 4 s ahead and its playlist waits
// for nothing. Every other copy runs ahead by whole pieces, eight of them at most.
func TestACopied4KHEVCChannelIsReadFourSecondsAhead(t *testing.T) {
	for name, tc := range map[string]struct {
		video core.StreamInfo
		ahead bool
	}{
		"HEVC 2160p":         {core.StreamInfo{Type: "video", Codec: "hevc", Width: 3840, Height: 2160}, false},
		"H.264 2160p":        {core.StreamInfo{Type: "video", Codec: "h264", Width: 3840, Height: 2160}, true},
		"HEVC 1080p":         {core.StreamInfo{Type: "video", Codec: "hevc", Width: 1920, Height: 1080}, true},
		"HEVC, size unknown": {core.StreamInfo{Type: "video", Codec: "hevc"}, true},
	} {
		gen := &tsGen{cc: map[int]byte{}, gop: 50, dts: 900000}
		tap, feed := keyStartTap()
		feed(gen.psi())
		for gen.frame < 750 { // 30 s, a full picture every 2 s
			feed(gen.next())
		}
		s := &Service{}
		ss := &session{}
		g := &inputGrant{ctx: t.Context(), tap: tap, steady: true, reserve: 12 * time.Second}
		s.inputRelay.bySess = map[*session]*inputGrant{ss: g}
		rd := &tapReader{g: g, pace: &tapPace{}}
		tap.active[rd] = struct{}{}
		p := &relayProducer{s: s, cut: 2 * time.Second, dec: core.Decision{VideoCopy: true, Container: transcode.ContainerMPEGTS},
			info: core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{tc.video}},
			tl:   newOwnedTimeline("4k", slog.New(slog.DiscardHandler), nil, 12*time.Second, nil)}
		p.bind(ss)
		p.tl.expectStart(1, s.relayCopyTarget(ss, p.info, p.cut))
		p.mu.Lock()
		p.setHandOverLocked(p.cut)
		p.mu.Unlock()
		lead := time.Duration(g.handOver.Load())
		end := tap.paceLocked(rd, 0)
		ahead := time.Duration(tap.clockAtLocked(end)-tap.clockAtLocked(0)) * time.Second / tsClockHz
		if tc.ahead {
			if lead == 0 || p.tl.handOver != lead || p.tl.startPieces == 0 {
				t.Errorf("%s: lead %v, playlist %v, %d pieces waited for", name, lead, p.tl.handOver, p.tl.startPieces)
			}
		} else if lead != 0 || p.tl.handOver != 0 || p.tl.startPieces != 0 || ahead > tapPaceLead+300*time.Millisecond {
			t.Errorf("%s: lead %v, playlist %v, %d pieces waited for, %v ahead", name, lead, p.tl.handOver, p.tl.startPieces, ahead)
		}
	}
}
