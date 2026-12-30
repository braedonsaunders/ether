package livetv

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaproc"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// A copied channel's app gets the pieces that are there until it has enough in hand
// to ask again after a target; what comes on top is kept against the provider's gaps.
func TestACopyHandsOverWholePiecesUntilTheAppHasEnough(t *testing.T) {
	const piece, target = 4 * time.Second, 6 * time.Second
	for name, tc := range map[string]struct {
		lead   time.Duration
		listed int
	}{"copied": {handOver(target, piece), 3}, "converted": {0, 1}} {
		clock := time.Unix(1_000_000, 0)
		tl := newOwnedTimeline("hand", slog.New(slog.DiscardHandler), func() time.Time { return clock }, 12*time.Second, nil)
		tl.expectStart(1, target)
		tl.setHandOver(tc.lead, 0)
		for range 5 {
			tl.ingest(&ownedSegment{ext: "ts", dur: piece})
		}
		if len(tl.window) != tc.listed {
			t.Errorf("%s: %d pieces listed at once, want %d", name, len(tl.window), tc.listed)
		}
		if tl.depth() != time.Duration(5-tc.listed)*piece {
			t.Errorf("%s: %v kept", name, tl.depth())
		}
	}
}

// The first list holds the pieces that only have to be cut: an app looks again only
// after a target. It doesn't wait for one that the provider has not sent.
func TestTheFirstListHoldsThePiecesThatAreThere(t *testing.T) {
	clock := time.Unix(1_000_000, 0)
	begin := func(pieces int) *ownedTimeline {
		tl := newOwnedTimeline("first", slog.New(slog.DiscardHandler), func() time.Time { return clock }, 12*time.Second, nil)
		tl.expectStart(1, 6*time.Second)
		tl.setHandOver(11*time.Second, pieces)
		tl.ingest(&ownedSegment{ext: "ts", dur: 4 * time.Second})
		return tl
	}
	for _, pieces := range []int{0, 1} {
		if tl := begin(pieces); len(tl.window) != 1 {
			t.Errorf("%d pieces there: the list waits", pieces)
		}
	}
	tl := begin(2)
	if len(tl.window) != 0 {
		t.Fatal("listed the first piece alone while the second was being cut")
	}
	tl.ingest(&ownedSegment{ext: "ts", dur: 4 * time.Second})
	if len(tl.window) != 2 {
		t.Fatalf("%d pieces listed, want 2", len(tl.window))
	}
	tl = begin(2)
	clock = clock.Add(startPiecesWait)
	tl.tickLocked(clock)
	if len(tl.window) != 1 {
		t.Fatal("a piece that was cut otherwise holds the opening up")
	}
}

// The reconnect screen stands in for a picture that the app no longer has. While it
// still plays what it was given ahead, the provider may be back.
func TestNoReconnectScreenWhileTheAppStillPlays(t *testing.T) {
	const target = 6 * time.Second
	for name, tc := range map[string]struct {
		apple bool
		slate time.Duration
	}{"other players": {false, 14 * time.Second}, "Apple's, which leaves a list that stands": {true, 5 * target / 4}} {
		clock := time.Unix(1_000_000, 0)
		tl := newOwnedTimeline("still", slog.New(slog.DiscardHandler), func() time.Time { return clock }, 12*time.Second,
			func(slateProfile) *slateClip { return &slateClip{ext: "ts", dur: 2 * time.Second, data: slateTS(0)} })
		health := UpstreamHealth{Kind: "ts", Stalled: true, Failed: true}
		tl.inputHealth = func() (UpstreamHealth, bool) { return health, true }
		tl.setRelayOutputDeadline(false, true, false)
		tl.leavesStill.Store(tc.apple)
		tl.expectStart(1, target)
		tl.setHandOver(20*time.Second, 3)
		for range 5 {
			tl.ingest(&ownedSegment{ext: "ts", dur: 4 * time.Second})
		}
		clock = clock.Add(tc.slate - time.Millisecond)
		tl.tickLocked(clock)
		if len(tl.window) != 5 || tl.slateSegments != 0 {
			t.Fatalf("%s: %d pieces, %d of the reconnect screen before %v", name, len(tl.window), tl.slateSegments, tc.slate)
		}
		clock = clock.Add(time.Millisecond)
		tl.tickLocked(clock)
		if tl.slateSegments != 1 {
			t.Fatalf("%s: no reconnect screen after %v", name, tc.slate)
		}
	}
}

// The reader of a copied input runs ahead by whole pieces, and by no more than before
// once an encoder reads there.
func TestTheReaderOfACopyRunsAheadByWholePieces(t *testing.T) {
	gen := &tsGen{cc: map[int]byte{}, gop: 100, dts: 900000}
	tap, feed := keyStartTap()
	feed(gen.psi())
	for gen.frame < 700 { // 28 s, a full picture every 4 s
		feed(gen.next())
	}
	g := &inputGrant{steady: true, reserve: 12 * time.Second}
	ahead := func() time.Duration {
		rd := &tapReader{g: g, pace: &tapPace{}}
		return time.Duration(tap.clockAtLocked(tap.paceLocked(rd, 0))-tap.clockAtLocked(0)) * time.Second / tsClockHz
	}
	near := func(got, want time.Duration) bool { return got > want-time.Second && got < want+time.Second }
	if got := ahead(); !near(got, tapPaceLead) {
		t.Fatalf("an encoder's reader runs %v ahead", got)
	}
	g.handOver.Store(int64(11 * time.Second))
	if got := ahead(); !near(got, 11*time.Second) {
		t.Fatalf("a copy's reader runs %v ahead", got)
	}
	tap.active[&tapReader{g: g}] = struct{}{}
	if n := tap.wholePieces(g, time.Second); n != 2 {
		t.Fatalf("%d whole pieces within 11 s, want 2", n)
	}
	g.handOver.Store(0)
	if n := tap.wholePieces(g, time.Second); n > 1 {
		t.Fatalf("%d whole pieces within 4 s", n)
	}
}

// The reader of a copied 4K channel lets ffmpeg have more than 11 s at once. With a full
// picture every half second that is more pieces than its list of twelve named, and a
// piece the list no longer names ends the run and gives the player two breaks.
func TestFFmpegsListNamesAllThatTheReaderLetsItHave(t *testing.T) {
	s, ss := &Service{}, &session{}
	hd := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080}}}
	uhd := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "hevc", Width: 3840, Height: 2160}}}
	for _, tc := range []struct {
		name string
		info core.MediaInfo
		gop  int
	}{{"HD, 0.52 s", hd, 13}, {"4K, 1 s", uhd, 25}, {"4K, 0.52 s", uhd, 13}, {"4K, 0.24 s", uhd, 6}} {
		gen := &tsGen{cc: map[int]byte{}, gop: tc.gop, dts: 900000}
		tap, feed := keyStartTap()
		feed(gen.psi())
		for gen.frame < 750 { // 30 s sent at once
			feed(gen.next())
		}
		target := s.relayCopyTarget(ss, tc.info, 2*time.Second)
		g := &inputGrant{steady: true, reserve: 12 * time.Second}
		g.handOver.Store(int64(handOver(target, time.Duration(tc.gop)*40*time.Millisecond)))
		end, pieces := tap.paceLocked(&tapReader{g: g, pace: &tapPace{}}, 0), 0
		for _, m := range tap.marks {
			if m.key && m.off < end {
				pieces++
			}
		}
		t.Logf("%s: target %v, %d pieces at once", tc.name, target, pieces)
		if pieces > transcode.LiveOpeningList {
			t.Errorf("%s: ffmpeg gets %d pieces at once, its list names %d", tc.name, pieces, transcode.LiveOpeningList)
		}
	}
}

// The distance of the full pictures decides whether a channel can be copied. It has
// to be known also right after it was reported to the source's history.
func TestTheDistanceOfFullPicturesOutlivesItsReport(t *testing.T) {
	gen := &tsGen{cc: map[int]byte{}, gop: 100, dts: 900000}
	tap, feed := keyStartTap()
	feed(gen.psi())
	for gen.frame < 250 {
		feed(gen.next())
	}
	s, ss := &Service{}, &session{}
	g := &inputGrant{ctx: t.Context(), tap: tap}
	s.inputRelay.bySess = map[*session]*inputGrant{ss: g}
	before := s.tuneSourceGOP(ss)
	tap.mu.Lock()
	tap.evidenceLocked()
	tap.mu.Unlock()
	if after := s.tuneSourceGOP(ss); before < 3*time.Second || after != before {
		t.Fatalf("%v before the report, %v after it", before, after)
	}
}

// The provider sends some seconds at once. The channel is copied, its size is known
// although the first full picture lies far back in them, and the first list holds
// every whole piece that was sent, up to what an app needs.
func TestACopiedChannelOpensWithWhatTheProviderSentAhead(t *testing.T) {
	m, ff := steadyBridgeTestManager(t)
	for _, gop := range []int{4, 10} {
		t.Run(fmt.Sprintf("a full picture every %d s", gop), func(t *testing.T) {
			f := filepath.Join(t.TempDir(), "in.ts")
			if out, err := mediaproc.CommandContext(t.Context(), time.Minute, ff, "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=64x64:rate=25", "-f", "lavfi", "-i", "sine=f=440:r=48000", "-t", "40",
				"-c:v", "libx264", "-preset", "ultrafast", "-g", fmt.Sprint(25*gop), "-sc_threshold", "0", "-pix_fmt", "yuv420p", "-c:a", "aac", "-f", "mpegts", f).CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, out)
			}
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			at := func(sec int) int { return len(b) / tsPacket * sec / 40 * tsPacket }
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "video/mp2t")
				_, _ = w.Write(b[at(1):at(3)]) // joins in the middle of a group
				w.(http.Flusher).Flush()
				time.Sleep(100 * time.Millisecond)
				_, _ = w.Write(b[at(3):at(36)])
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			t.Cleanup(up.Close)
			s := testService(t, Options{HTTPClient: up.Client(), Transcoder: m, Stability: func() string { return stabilityBalanced }})
			if _, err := s.ImportSource(t.Context(), Source{ID: "p", Name: "P", MaxConnections: 1, Playlist: "#EXTM3U\n#EXTINF:-1 tvg-id=\"x\",X\n" + up.URL + "/live/x.ts\n"}); err != nil {
				t.Fatal(err)
			}
			cs, err := s.Channels(t.Context())
			if err != nil || len(cs) != 1 {
				t.Fatal(len(cs), err)
			}
			u := &core.User{ID: 1, IsOwner: true}
			info, err := s.Tune(t.Context(), u, cs[0].ID, core.ClientCaps{ClientID: "tv", Protocol: "plex", VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, HLSContainers: []string{"mpegts"}})
			if err != nil {
				t.Fatal(err)
			}
			ss, err := s.getSession(t.Context(), info.ID, u)
			if err != nil {
				t.Fatal(err)
			}
			ss.mu.Lock()
			p := ss.owned.relay
			ss.mu.Unlock()
			p.mu.Lock()
			copied, v := p.dec.VideoCopy, p.info.Video()
			p.mu.Unlock()
			if !copied || v == nil || v.Width != 64 {
				t.Fatalf("copied %t, picture %+v", copied, v)
			}
			p.tl.mu.Lock()
			defer p.tl.mu.Unlock()
			if n := len(p.tl.window); n < 2 || p.tl.window[0].dur < time.Duration(gop-1)*time.Second {
				t.Fatalf("%d pieces in the first list, the first of %v", n, p.tl.window[0].dur)
			}
		})
	}
}

// One full picture that comes late must not empty the store into the app for the rest
// of the evening: the next stumble would find nothing on Ether's side.
func TestOneLatePieceIsForgotten(t *testing.T) {
	s, ss := &Service{}, &session{}
	g := &inputGrant{ctx: t.Context()}
	s.inputRelay.bySess = map[*session]*inputGrant{ss: g}
	p := &relayProducer{s: s, cut: 2 * time.Second, gop: 2 * time.Second, dec: core.Decision{VideoCopy: true},
		info: core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}},
		tl:   newOwnedTimeline("late", slog.New(slog.DiscardHandler), nil, 12*time.Second, nil)}
	p.bind(ss)
	p.tl.expectStart(1, 2*time.Second)
	cut := func(d time.Duration) time.Duration {
		seg := &ownedSegment{ext: "m4s", dur: d}
		if p.accept(seg) {
			p.tl.ingest(seg)
		}
		return time.Duration(g.handOver.Load())
	}
	usual := cut(2 * time.Second)
	if usual != handOver(2*time.Second, 2*time.Second) {
		t.Fatalf("runs %v ahead", usual)
	}
	if d := cut(6 * time.Second); d != handOver(2*time.Second, 6*time.Second) {
		t.Fatalf("runs %v ahead after a piece of 6 s", d)
	}
	for range len(p.pieces) {
		cut(2 * time.Second)
	}
	if d := time.Duration(g.handOver.Load()); d != usual {
		t.Fatalf("still runs %v ahead eight pieces later, want %v", d, usual)
	}
	p.mu.Lock()
	p.setHandOverLocked(30 * time.Second)
	p.mu.Unlock()
	if d := time.Duration(g.handOver.Load()); d > handOver(2*time.Second, relayCopyTargetLimit) {
		t.Fatalf("runs %v ahead after a gap of 30 s", d)
	}
}
