package livetv

import (
	"log/slog"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// One missing IDR at the loop of a 1.92s source gave an iPad a
// reconnect screen and permanently converted the rest of the channel.
func TestAppleKeepsOneDoubleCutWhenOpeningHasRoom(t *testing.T) {
	for _, platform := range []string{"iOS", "iPadOS", "tvOS"} {
		t.Run(platform, func(t *testing.T) {
			const piece = 1920 * time.Millisecond
			s := &Service{o: Options{Logger: slog.New(slog.DiscardHandler), Now: time.Now}}
			ss := &session{ctx: t.Context(), caps: core.ClientCaps{Platform: platform, Protocol: "vela", Product: "Vela"}}
			info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}}
			p := s.newRelayProducer(ss, info, ss.caps, core.Decision{VideoCopy: true, Container: transcode.ContainerMPEGTS}, relaySegment)
			tline := p.tl
			tline.slates = nil
			tap, feed := keyStartTap()
			gen := &tsGen{cc: map[int]byte{}, gop: 48, dts: 900000}
			feed(gen.psi())
			for gen.frame < 200 {
				feed(gen.next())
			}
			g := &inputGrant{ctx: t.Context(), tap: tap, steady: true, reserve: 12 * time.Second}
			tap.active[&tapReader{g: g}] = struct{}{}
			s.inputRelay.bySess = map[*session]*inputGrant{ss: g}
			p.setHandOverLocked(piece)
			part := func(d time.Duration) *ownedSegment { return &ownedSegment{dur: d, ext: "ts"} }
			opening := []*ownedSegment{part(piece), part(piece), part(piece)}
			if !p.copyFits(opening) {
				t.Fatal("opening refused")
			}
			tline.ingestBatch(opening)
			target := tline.targetDuration()
			if !tline.started() || tline.elapsed < target+lookMargin {
				t.Fatal("not enough picture until next look")
			}
			if !p.copyFits([]*ownedSegment{part(2 * piece)}) || p.overlong {
				t.Fatalf("a missing picture converts the channel under a target of %s", target)
			}
			if target != tline.targetDuration() || segmentHLSTarget(2*piece) > target {
				t.Fatal("Apple will reject the playlist")
			}
			if p.copyFits([]*ownedSegment{part(3 * piece)}) {
				t.Fatal("an unplayable cut was accepted")
			}
		})
	}
}
