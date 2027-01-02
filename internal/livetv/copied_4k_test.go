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

// Plex on Apple's devices waits for a first list of 6.5 s. The reader of a 4K HEVC copy
// runs that far ahead until the list is out, and 4 s from then on.
func TestThe4KReaderCoversTheWaitOfPlexOnApple(t *testing.T) {
	for name, tc := range map[string]struct {
		caps core.ClientCaps
		lead time.Duration
	}{
		"Plex on Apple TV": {plexTV, plexAppleOpening + 2*time.Second},
		"Plex tvOS":        {core.ClientCaps{Protocol: "plex", Product: "Plex", Platform: "tvOS"}, plexAppleOpening + 2*time.Second},
		"iPhone":           {core.ClientCaps{Protocol: "plex", Product: "Plex for iOS", Platform: "iOS"}, 0},
		"iPad":             {core.ClientCaps{Protocol: "plex", Product: "Plex", Platform: "iPadOS"}, 0},
		"Mac":              {core.ClientCaps{Protocol: "plex", Product: "Plex HTPC", Platform: "macOS"}, 0},
		"Plezy":            {core.ClientCaps{Protocol: "plex", Product: "Plezy", Platform: "tvOS"}, 0},
		"Plex on Android":  {core.ClientCaps{Protocol: "plex", Platform: "Android"}, 0},
	} {
		s, ss, g := &Service{}, &session{}, &inputGrant{ctx: t.Context(), steady: true}
		s.inputRelay.bySess = map[*session]*inputGrant{ss: g}
		p := &relayProducer{s: s, cut: 2 * time.Second, caps: tc.caps, dec: core.Decision{VideoCopy: true, Container: transcode.ContainerMPEGTS},
			info: core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "hevc", Width: 3840, Height: 2160}}},
			tl:   newOwnedTimeline("4k", slog.New(slog.DiscardHandler), nil, 12*time.Second, nil)}
		p.bind(ss)
		p.tl.expectStart(1, 11*time.Second)
		lead := func(want time.Duration) {
			t.Helper()
			p.mu.Lock()
			p.setHandOverLocked(p.cut)
			p.mu.Unlock()
			if got := time.Duration(g.handOver.Load()); got != want || p.tl.handOver != 0 || p.tl.startPieces != 0 {
				t.Errorf("%s: the reader runs %v ahead, want %v; the playlist %v, %d pieces", name, got, want, p.tl.handOver, p.tl.startPieces)
			}
		}
		lead(tc.lead)
		p.tl.ingest(&ownedSegment{ext: "ts", dur: 2 * time.Second})
		if !p.tl.started() {
			t.Fatal("no list")
		}
		lead(0)
	}
}

// The lead for the first list ends by itself with the first piece behind it, also on a
// channel whose pieces are all of one length.
func TestThe4KReaderComesBackOnceTheListIsOut(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	p := plexAppleProducer(t, "mpegts", plexTV, &now, core.Decision{VideoCopy: true, Container: transcode.ContainerMPEGTS}, 0)
	p.info = core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "hevc", Width: 3840, Height: 2160}}}
	p.cut, p.copyFirst, p.openedMedia = 2*time.Second, true, true
	ss, g := &session{}, &inputGrant{ctx: t.Context(), steady: true}
	p.s.inputRelay.bySess = map[*session]*inputGrant{ss: g}
	p.bind(ss)
	p.tl.expectStart(1, 11*time.Second)
	for i := range 8 {
		out := p.tl.started()
		seg := &ownedSegment{ext: "ts", dur: 2 * time.Second, data: []byte("piece"), format: mediaFormat{video: "hevc"}}
		if !p.accept(seg) {
			t.Fatalf("piece %d is left out", i)
		}
		if lead := time.Duration(g.handOver.Load()); (lead == 0) != out {
			t.Fatalf("piece %d: list out %t, the reader runs %v ahead", i, out, lead)
		}
		p.tl.ingest(seg)
		now = now.Add(100 * time.Millisecond)
	}
	if !p.tl.started() {
		t.Fatal("no list")
	}
}
