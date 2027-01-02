package livetv

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// scriptedCopy lists each cut of a copy once its last picture has arrived: the
// lengths are those of the cuts, in seconds, and nothing comes after the last.
type scriptedCopy struct {
	core.HLSSession
	mu    sync.Mutex
	start time.Time
	cuts  []float64
	after map[int]float64 // seconds from the cut before, where they aren't the cut's length
	ext   string
}

// takes is how long after the cut before cut i arrives.
func (c *scriptedCopy) takes(i int) time.Duration {
	d, ok := c.after[i]
	if !ok {
		d = c.cuts[i]
	}
	return time.Duration(d * float64(time.Second))
}

func (c *scriptedCopy) Close() error { return nil }
func (c *scriptedCopy) ServeSegment(w http.ResponseWriter, _ *http.Request, n int) {
	fmt.Fprintf(w, "cut-%d", n)
}
func (c *scriptedCopy) ServePlaylist(w http.ResponseWriter, _ *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n")
	if c.ext == "m4s" {
		fmt.Fprint(w, "#EXT-X-MAP:URI=\"init.mp4\"\n")
	}
	var end time.Duration
	for i, d := range c.cuts {
		// The first three come at once, from the input's backlog.
		if i >= 3 {
			end += c.takes(i)
		}
		if time.Since(c.start) >= end {
			fmt.Fprintf(w, "#EXTINF:%.3f,\n%05d.%s\n", d, i, c.ext)
		}
	}
}

// brokenEncoder starts producers that never bring a picture.
type brokenEncoder struct {
	decisionTranscoder
	copyOnly bool // converting is not allowed
}

func (e *brokenEncoder) Decide(info core.MediaInfo, caps core.ClientCaps, o core.DecideOptions) core.Decision {
	if e.copyOnly {
		o.DirectStream = true
	}
	return e.decisionTranscoder.Decide(info, caps, o)
}

func (*brokenEncoder) StartHLS(context.Context, core.HLSRequest) (core.HLSSession, error) {
	return &scriptedCopy{ext: "ts"}, nil
}

// Once a copied channel has shown its first picture it stays copied while the
// provider sends. A change of the picture's format under a running player stood
// still for four seconds on a tablet, and for good on a TV box.
func TestARunningCopyStaysCopied(t *testing.T) {
	steady := []float64{2, 2, 2, 2, 2}
	with := func(cuts ...float64) []float64 { return append(append([]float64(nil), steady...), cuts...) }
	for _, tc := range []struct {
		name      string
		container string
		cuts      []float64
		silent    bool // the provider has stopped sending
		copyFirst bool
		restarts  bool // Ether's own producer, once it has brought nothing for producerHangs
		aired     int
	}{
		{name: "TS, a cut after 3.9 s", cuts: with(3.9, 2, 2), aired: 8},
		{name: "MP4, a cut of 2.56 s", container: transcode.ContainerFMP4, cuts: with(2.56, 2, 2), aired: 8},
		{name: "MP4, long GOP then ordinary cuts", container: transcode.ContainerFMP4, cuts: with(4.98, 6.1, 2, 2), aired: 9},
		{name: "MP4, a cut of 4 s", container: transcode.ContainerFMP4, cuts: with(4, 2, 2), aired: 8},
		{name: "a gap of 5 s between keyframes, three times", cuts: with(5, 2, 5, 2, 5, 2), aired: 11},
		{name: "a keyframe every 10 s", cuts: with(10, 10, 10, 2), aired: 9},
		{name: "a keyframe every 10.4 s", cuts: with(10.4, 10.4, 10.4, 2), aired: 9},
		{name: "a keyframe every 12 s", cuts: with(12, 12, 12, 2), aired: 9},
		{name: "no keyframe any more", cuts: steady, restarts: true, aired: 5},
		{name: "no keyframe any more, Copy first", cuts: steady, copyFirst: true, aired: 5},
		{name: "the provider is silent", cuts: steady, silent: true, aired: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				s := &Service{ctx: ctx, o: Options{Logger: slog.New(slog.DiscardHandler), Now: time.Now}}
				s.setTranscoder(&brokenEncoder{})
				ss := &session{ctx: ctx, ready: true, copyFirst: tc.copyFirst, info: SessionInfo{ID: "copied", Channel: Channel{ID: directChannelPrefix + "1", Kind: "iptv"}}}
				h := UpstreamHealth{Kind: "ts", Connected: true, LiveSocket: true}
				g := &inputGrant{ctx: ctx, cancel: func() {}}
				g.snap.Store(&healthSnap{h: h})
				s.inputRelay.health.Store(ss, g)
				g.resources = map[string]*relayResource{"0": {name: "input.ts"}}
				s.inputRelay.bySess = map[*session]*inputGrant{ss: g}
				info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}}
				dec := core.Decision{Container: transcode.ContainerMPEGTS, VideoCopy: true, AudioCopy: true}
				relay := &scriptedCopy{start: time.Now(), cuts: tc.cuts, ext: "ts"}
				if tc.container != "" {
					dec.Container, relay.ext = tc.container, "m4s"
				}
				p := s.newRelayProducer(ss, info, ss.caps, dec, 2*time.Second)
				p.tl.slates = func(slateProfile) *slateClip {
					return &slateClip{ext: "ts", dur: 2 * time.Second, data: slateTS(0)}
				}
				if err := p.adopt("copied", relay, func() {}, info, dec, 2*time.Second, true); err != nil {
					t.Fatal(err)
				}
				lease := s.runRelay(ss, p)
				defer lease.release()

				var last time.Duration
				for _, d := range tc.cuts[3:] {
					last += time.Duration(d * float64(time.Second))
				}
				time.Sleep(last + 300*time.Millisecond)
				if tc.silent {
					h.Connected, h.LiveSocket, h.Stalled, h.DataAge = false, false, true, 3*time.Second
					g.snap.Store(&healthSnap{h: h})
				}
				state := func() (escalated, askedSteady bool) {
					p.mu.Lock()
					defer p.mu.Unlock()
					return p.escalated, p.steadyBusy || p.steady != nil || !p.steadyRetryAt.IsZero()
				}
				if escalated, _ := state(); escalated {
					t.Fatal("a running copy was converted")
				}
				p.tl.mu.Lock()
				aired := len(p.tl.pending)
				for _, seg := range slices.Concat(p.tl.history, p.tl.window) {
					if !seg.slate {
						aired++
					}
				}
				target, cards := p.tl.target, p.tl.slateRuns
				p.tl.mu.Unlock()
				if cards != 0 {
					t.Errorf("the reconnect screen came %d times", cards)
				}
				if aired != tc.aired || target != 2*time.Second {
					t.Errorf("%d cuts aired at a target of %s, want %d at 2s", aired, target, tc.aired)
				}
				producer := func() int {
					p.mu.Lock()
					defer p.mu.Unlock()
					return p.gen
				}
				if tc.restarts {
					time.Sleep(producerHangs - time.Second)
					if producer() != 0 {
						t.Fatalf("another producer before %s without a cut", producerHangs)
					}
					time.Sleep(1200 * time.Millisecond)
					if escalated, _ := state(); escalated || producer() != 1 {
						t.Errorf("%d producers started, converted %t, want the copy started anew", producer(), escalated)
					}
				}
				if tc.restarts || tc.silent || tc.copyFirst {
					// The channel stays for silentChannelEnd, and its producer is
					// started anew at most once in producerHangs.
					time.Sleep(time.Until(relay.start.Add(last + silentChannelEnd - time.Second)))
					if p.tl.relayFailure() != nil {
						t.Error("the channel ended early")
					}
					if n := producer(); n > int(silentChannelEnd/producerHangs) {
						t.Errorf("%d producers in %s", n, silentChannelEnd)
					}
					if escalated, _ := state(); escalated != tc.restarts {
						t.Errorf("converted %t", escalated)
					}
					time.Sleep(5 * time.Second)
					if p.tl.relayFailure() == nil {
						t.Errorf("the channel goes on without a picture after %s", silentChannelEnd)
					}
				}
				if _, asked := state(); asked && !tc.restarts {
					t.Error("asked for another encoder")
				}
			})
		})
	}
}

// While no encoder can take over a damaged copy, a web page gets none of it. The input
// keeps sending, so only this brings the channel to another one, also when it sends in
// bursts. No encoder is asked for meanwhile: that would end the checks.
func TestAWebPageLeavesADamagedInputNoEncoderTakesOver(t *testing.T) {
	for name, tc := range map[string]struct {
		caps core.ClientCaps
		age  time.Duration // of the input's last data
	}{
		"a steady input":                        {caps: core.ClientCaps{Product: "Jellyfin Web"}},
		"bursts":                                {caps: core.ClientCaps{Product: "Jellyfin Web"}, age: 2 * time.Second},
		"a player that leaves a still playlist": {caps: core.ClientCaps{Protocol: "vela", Platform: "web", NativeBrowserLiveHLS: true}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				var log lockedBuffer
				client := &http.Client{Transport: lifecycleTransport(func(r *http.Request) (*http.Response, error) {
					return &http.Response{Request: r, StatusCode: 404, Header: make(http.Header), Body: http.NoBody}, nil
				})}
				s := &Service{ctx: ctx, o: Options{Logger: slog.New(slog.NewTextHandler(&log, nil)), Now: time.Now, HTTPClient: client},
					inputRelay: inputRelay{host: "unused.test", grants: make(map[[32]byte]*inputGrant), bySess: make(map[*session]*inputGrant)}}
				s.history.s = s
				s.setTranscoder(&brokenEncoder{copyOnly: true})
				channel := Channel{ID: directChannelPrefix + "1", Kind: "iptv", OwnerStreamSources: true, StreamSources: []StreamSource{
					{ID: "0", URL: "http://provider.test/0.ts", Enabled: true}, {ID: "1", URL: "http://provider.test/1.ts", Enabled: true}}}
				ss := &session{ctx: ctx, ready: true, info: SessionInfo{ID: "damaged", Channel: channel}, inputSource: channel.StreamSources[0]}
				g := &inputGrant{ctx: ctx, cancel: func() {}, resources: map[string]*relayResource{"0": {name: "input.ts"}}}
				g.snap.Store(&healthSnap{h: UpstreamHealth{Kind: "ts", Connected: true, LiveSocket: true, DataAge: tc.age}})
				s.inputRelay.health.Store(ss, g)
				s.inputRelay.bySess[ss] = g
				info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}}
				dec := core.Decision{Container: transcode.ContainerMPEGTS, VideoCopy: true, AudioCopy: true}
				p := s.newRelayProducer(ss, info, tc.caps, dec, 2*time.Second)
				p.tl.slates = func(slateProfile) *slateClip {
					return &slateClip{ext: "ts", dur: 2 * time.Second, data: slateTS(0)}
				}
				p.damageRetryAt = time.Now().Add(steadyRetry)
				// Five pieces are listed, then none any more.
				if err := p.adopt("copied", &scriptedCopy{start: time.Now(), cuts: []float64{2, 2, 2, 2, 2}, ext: "ts"}, func() {}, info, dec, 2*time.Second, true); err != nil {
					t.Fatal(err)
				}
				lease := s.runRelay(ss, p)
				defer lease.release()
				time.Sleep(10*time.Second + producerHangs - 2*time.Second)
				p.mu.Lock()
				escalated := p.escalated
				p.mu.Unlock()
				if escalated {
					t.Error("its copy is no longer checked")
				}
				time.Sleep(3 * time.Second)
				if !strings.Contains(log.String(), `reason="input damaged"`) {
					t.Errorf("the web page was not taken to another input:\n%s", log.String())
				}
			})
		})
	}
}

// A web page's copy that no encoder can take over stays a copy with all its checks,
// whatever asked for the encoder.
func TestAWebPagesCopyIsCheckedWithoutAnEncoder(t *testing.T) {
	s := testService(t, Options{})
	s.setTranscoder(&brokenEncoder{copyOnly: true})
	ss := &session{ctx: t.Context(), info: SessionInfo{ID: "refused", Channel: Channel{ID: "c"}}, inputSource: StreamSource{ID: "src"}}
	info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}}
	p := s.newRelayProducer(ss, info, core.ClientCaps{Product: "Jellyfin Web"}, core.Decision{Container: "mpegts", VideoCopy: true}, 2*time.Second)
	p.escalate(t.Context(), "copy cannot cut segments from this source")
	if p.escalated {
		t.Fatal("its copy is no longer checked")
	}
}

// workingEncoder starts producers that cut every two seconds, and copies with the
// given cuts.
type workingEncoder struct {
	decisionTranscoder
	copied []float64
}

func (e *workingEncoder) StartHLS(_ context.Context, req core.HLSRequest) (core.HLSSession, error) {
	if req.Decision.VideoCopy {
		return &scriptedCopy{start: time.Now(), cuts: e.copied, after: map[int]float64{0: 0}, ext: "ts"}, nil
	}
	return &scriptedCopy{start: time.Now(), cuts: slices.Repeat([]float64{2}, 200), ext: "ts"}, nil
}

// A channel with a keyframe every 10.4 s and a gap of 12.43 s every 64 s showed the
// reconnect screen at each of those gaps for as long as it was watched: a cut that
// long can't air. The first one ends the copy for the rest of the run, if the
// provider was sending all the time. A jump in the timestamps doesn't.
func TestAGapTooLongToCopyEndsACopy(t *testing.T) {
	const gap, jump = 12.43, 600
	// Five cuts of 2 s, then five before each of the given ones and after the last.
	seams := func(gop float64, cuts ...float64) []float64 {
		between := slices.Repeat([]float64{gop}, 5)
		all := slices.Concat([]float64{2, 2, 2, 2, 2}, between)
		for _, d := range cuts {
			all = append(append(all, d), between...)
		}
		return all
	}
	for _, tc := range []struct {
		name      string
		caps      core.ClientCaps
		cuts      []float64
		after     map[int]float64
		silent    bool      // the provider sends nothing for 13 s before cut 10
		restarted []float64 // what the copy cuts that is started anew after the last of cuts
		copyFirst bool
		converted int // the cut that ends the copy; 0 none
		cards     int // how often the reconnect screen came
	}{
		{name: "three gaps", cuts: seams(10.4, gap, gap, gap), converted: 10, cards: 1},
		{name: "a gap after a cut that came half a second late", cuts: seams(10.4, 12.4), after: map[int]float64{9: 10.9, 10: 11.9}, converted: 10},
		{name: "13 s without data, then a jump over them", cuts: seams(10.4, 14), after: map[int]float64{10: 13.5}, silent: true, cards: 1},
		{name: "two jumps", cuts: seams(10.4, jump, jump), after: map[int]float64{10: 0.1, 16: 0.1}},
		{name: "a keyframe every 10 s, a jump makes one cut 13 s long", cuts: seams(10, 13), after: map[int]float64{10: 10}, cards: 1},
		{name: "a jump as a new producer starts", cuts: seams(10.4), restarted: []float64{jump, 2, 2, 2, 2}, cards: 1},
		{name: "three gaps, Copy first", cuts: seams(10.4, gap, gap, gap), copyFirst: true, cards: 3},
		{name: "iPhone", caps: core.ClientCaps{Product: "Vela", Platform: "ios"}, cuts: []float64{2, 2, 2, 2, 2, gap, 2, 2}, converted: 5, cards: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				s := &Service{ctx: ctx, o: Options{Logger: slog.New(slog.DiscardHandler), Now: time.Now}}
				s.history.s = s
				s.setTranscoder(&workingEncoder{copied: tc.restarted})
				ss := &session{ctx: ctx, ready: true, copyFirst: tc.copyFirst, caps: tc.caps, inputSource: StreamSource{ID: "src"},
					info: SessionInfo{ID: "gaps", Channel: Channel{ID: "gaps", Kind: "iptv"}}}
				sending := UpstreamHealth{Kind: "ts", Connected: true, LiveSocket: true}
				g := &inputGrant{ctx: ctx, cancel: func() {}}
				g.snap.Store(&healthSnap{h: sending})
				s.inputRelay.health.Store(ss, g)
				g.resources = map[string]*relayResource{"0": {name: "input.ts"}}
				s.inputRelay.bySess = map[*session]*inputGrant{ss: g}
				info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}}
				dec := core.Decision{Container: transcode.ContainerMPEGTS, VideoCopy: true, AudioCopy: true}
				relay := &scriptedCopy{start: time.Now(), cuts: tc.cuts, after: tc.after, ext: "ts"}
				p := s.newRelayProducer(ss, info, ss.caps, dec, 2*time.Second)
				p.tl.slates = func(slateProfile) *slateClip {
					return &slateClip{ext: "ts", dur: 2 * time.Second, data: slateTS(0)}
				}
				if err := p.adopt("copied", relay, func() {}, info, dec, 2*time.Second, true); err != nil {
					t.Fatal(err)
				}
				lease := s.runRelay(ss, p)
				defer lease.release()
				copied := func() bool {
					p.mu.Lock()
					defer p.mu.Unlock()
					return p.dec.VideoCopy && !p.escalated
				}
				at := relay.start
				for i := 3; i < len(tc.cuts); i++ {
					if i == 10 && tc.silent {
						g.snap.Store(&healthSnap{h: UpstreamHealth{Kind: "ts", Stalled: true, DataAge: 3 * time.Second}})
						time.Sleep(time.Until(at.Add(13 * time.Second)))
						g.snap.Store(&healthSnap{h: sending})
					}
					at = at.Add(relay.takes(i))
					if i == tc.converted && tc.caps.Platform == "" {
						time.Sleep(time.Until(at.Add(-100 * time.Millisecond)))
						if !copied() {
							t.Fatal("converted before the gap was over")
						}
					}
					time.Sleep(time.Until(at.Add(300 * time.Millisecond)))
					if want := tc.converted == 0 || i < tc.converted; copied() != want {
						t.Fatalf("after cut %d: copied %t, want %t", i, !want, want)
					}
				}
				if tc.restarted != nil {
					time.Sleep(producerHangs + 3*time.Second)
					p.mu.Lock()
					started := p.gen
					p.mu.Unlock()
					if started != 1 || !copied() {
						t.Fatalf("%d producers started, copied %t, want the copy started anew", started, copied())
					}
				}
				if got := p.tl.slateRunCount(); got != tc.cards {
					t.Errorf("the reconnect screen came %d times, want %d", got, tc.cards)
				}
				lease.release()
			})
		})
	}
}

// Apple's player never came back to a playlist that stood still for a segment
// of five seconds. It gets the reconnect screen and is converted, once.
func TestAppleLeavesAPlaylistThatStandsStill(t *testing.T) {
	short := make([]float64, 470)
	for i := range short {
		short[i] = 1.92
	}
	for _, tc := range []struct {
		name      string
		caps      core.ClientCaps
		cuts      []float64
		mp4       bool
		only      string        // why it may not be converted
		converted time.Duration // after the last cut that fits; 0 never
		aired     int
	}{
		{"iPhone, a gap of 5 s", core.ClientCaps{Product: "Vela", Platform: "ios"}, []float64{2, 2, 2, 2, 2, 5, 2, 2}, false, "", 3 * time.Second, 5},
		{"Safari, a gap of 5 s", core.ClientCaps{Product: "Vela", Platform: "web", NativeBrowserLiveHLS: true}, []float64{2, 2, 2, 2, 2, 5, 2, 2}, false, "", 3 * time.Second, 5},
		// What Vela's frontend makes of an iPhone's Safari, see
		// TestVelaKnowsABrowserWithApplesPlayer.
		{"Vela in an iPhone's Safari, a gap of 5 s", core.ClientCaps{Protocol: "vela", Product: "Vela", Platform: "web", AppleBrowserHLS: true}, []float64{2, 2, 2, 2, 2, 5, 2, 2}, true, "", 3 * time.Second, 5},
		{"Vela in Chrome, a gap of 5 s", core.ClientCaps{Protocol: "vela", Product: "Vela", Platform: "web"}, []float64{2, 2, 2, 2, 2, 5, 2, 2}, true, "", 0, 8},
		{"iPhone, MP4, a cut of 2.56 s", core.ClientCaps{Product: "Vela", Platform: "ios"}, []float64{2, 2, 2, 2, 2, 2.56, 2, 2}, true, "", 2560 * time.Millisecond, 5},
		{"iPhone, MP4, a cut of 2.4 s", core.ClientCaps{Product: "Vela", Platform: "ios"}, []float64{2, 2, 2, 2, 2, 2.4, 2, 2}, true, "", 0, 8},
		{"Apple TV, a cut of 2.6 s", core.ClientCaps{Product: "Plex for Apple TV", Platform: "tvOS"}, []float64{2, 2, 2, 2, 2, 2.6, 2, 2}, false, "", 2600 * time.Millisecond, 5},
		{"iPhone, a keyframe every 1.92 s for 15 minutes", core.ClientCaps{Product: "Vela", Platform: "ios"}, short, false, "", 0, len(short)},
		{"iPhone, Copy first, a gap of 5 s", core.ClientCaps{Product: "Vela", Platform: "ios"}, []float64{2, 2, 2, 2, 2, 5, 2, 2}, false, "copy first", 0, 7},
		{"iPhone, converting not allowed, a gap of 5 s", core.ClientCaps{Product: "Vela", Platform: "ios"}, []float64{2, 2, 2, 2, 2, 5, 2, 2}, false, "no encoder", 0, 7},
		{"Android, a gap of 5 s", core.ClientCaps{Product: "Vela", Platform: "android"}, []float64{2, 2, 2, 2, 2, 5, 2, 2}, false, "", 0, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				s := &Service{ctx: ctx, o: Options{Logger: slog.New(slog.DiscardHandler), Now: time.Now}}
				s.setTranscoder(&brokenEncoder{copyOnly: tc.only == "no encoder"})
				ss := &session{ctx: ctx, ready: true, copyFirst: tc.only == "copy first", caps: tc.caps, info: SessionInfo{ID: "apple", Channel: Channel{ID: directChannelPrefix + "1", Kind: "iptv"}}}
				g := &inputGrant{ctx: ctx, cancel: func() {}}
				g.snap.Store(&healthSnap{h: UpstreamHealth{Kind: "ts", Connected: true, LiveSocket: true}})
				s.inputRelay.health.Store(ss, g)
				g.resources = map[string]*relayResource{"0": {name: "input.ts"}}
				s.inputRelay.bySess = map[*session]*inputGrant{ss: g}
				info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}}
				dec := core.Decision{Container: transcode.ContainerMPEGTS, VideoCopy: true, AudioCopy: true}
				relay := &scriptedCopy{start: time.Now(), cuts: tc.cuts, ext: "ts"}
				if tc.mp4 {
					dec.Container, relay.ext = transcode.ContainerFMP4, "m4s"
				}
				p := s.newRelayProducer(ss, info, ss.caps, dec, 2*time.Second)
				p.tl.slates = func(slateProfile) *slateClip {
					return &slateClip{ext: "ts", dur: 2 * time.Second, data: slateTS(0)}
				}
				if err := p.adopt("copied", relay, func() {}, info, dec, 2*time.Second, true); err != nil {
					t.Fatal(err)
				}
				lease := s.runRelay(ss, p)
				defer lease.release()
				escalated := func() bool {
					p.mu.Lock()
					defer p.mu.Unlock()
					return p.escalated
				}
				if tc.converted > 0 {
					at := relay.start.Add(4*time.Second + tc.converted)
					time.Sleep(time.Until(at.Add(-200 * time.Millisecond)))
					if escalated() {
						t.Fatal("converted early")
					}
					time.Sleep(700 * time.Millisecond)
				} else {
					var length float64
					for _, d := range tc.cuts[3:] {
						length += d
					}
					time.Sleep(time.Duration(length*float64(time.Second)) + 300*time.Millisecond)
				}
				if got := escalated(); got != (tc.converted > 0 || tc.only == "no encoder") {
					t.Errorf("converted %t", got)
				}
				p.tl.mu.Lock()
				defer p.tl.mu.Unlock()
				aired := int(p.tl.nextSeq) - p.tl.slateSegments + len(p.tl.pending)
				if aired != tc.aired || (p.tl.slateRuns > 0) != (tc.converted > 0 || tc.only != "") {
					t.Errorf("%d cuts aired, %d reconnect screens", aired, p.tl.slateRuns)
				}
				for _, seg := range slices.Concat(p.tl.history, p.tl.window) {
					if tc.aired < len(tc.cuts) && segmentHLSTarget(seg.dur) > p.tl.target {
						t.Errorf("a segment of %s is listed", seg.dur)
					}
				}
			})
		})
	}
}

// decoderAt is a transcoder whose decode check runs path.
type decoderAt struct {
	decisionTranscoder
	path string
}

func (d *decoderAt) FFmpegPath() string { return d.path }

// Damage in one segment changes nothing. Only a picture that stays broken for
// three in a row, and as long as three targets, ends the copy.
func TestOnlyAPictureThatStaysBrokenEndsACopy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in for ffmpeg is a shell script")
	}
	bin := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nif grep -q bad; then echo 'error while decoding MB 1 1' >&2; echo 'error while decoding MB 2 2' >&2; fi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := testService(t, Options{Transcoder: &decoderAt{path: bin}})
	ss := &session{ctx: t.Context(), info: SessionInfo{ID: "damage", Channel: Channel{ID: "c"}}, inputSource: StreamSource{ID: "src"}}
	info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}}
	p := s.newRelayProducer(ss, info, core.ClientCaps{}, core.Decision{Container: "mpegts", VideoCopy: true}, 2*time.Second)
	length := 2 * time.Second
	air := func(data string) bool {
		seg := &ownedSegment{ext: "ts", dur: length, data: []byte(data), format: mediaFormat{known: true, video: "h264", width: 1280, height: 720}}
		ok := p.accept(seg)
		if ok {
			p.tl.ingest(seg)
		}
		return ok
	}
	for i := range 3 {
		if !air("good") {
			t.Fatalf("good segment %d was held back", i)
		}
	}
	for i, data := range strings.Fields("bad good bad bad good bad bad") {
		if !air(data) || p.damaged.Load() {
			t.Fatalf("segment %d (%s) ended the copy", i, data)
		}
	}
	// Segments of one second: three of them are gone sooner than two before.
	air("good")
	length = time.Second
	for i := range 5 {
		if !air("bad") || p.damaged.Load() {
			t.Fatalf("%d seconds of damage ended the copy", i+1)
		}
	}
	if air("bad") || !p.damaged.Load() {
		t.Error("a picture broken for three targets in a row went on as a copy")
	}
	if l := s.learnedHealth("c", ss.inputSource); l != nil {
		t.Errorf("the channel is marked for its next start: %+v", l)
	}
}

// A provider's segment that is longer than it promised is passed on as it is.
// Apple's player refuses such a playlist: there the encoder takes over.
func TestAPassedOnSegmentMayBeLonger(t *testing.T) {
	for _, apple := range []bool{false, true} {
		t.Run(fmt.Sprintf("apple %t", apple), func(t *testing.T) { passOnALongerSegment(t, apple) })
	}
}

func passOnALongerSegment(t *testing.T, apple bool) {
	tl := newOwnedTimeline("long", slog.New(slog.DiscardHandler), nil, 0, nil)
	in := newHLSIngest(tl, nil, slog.New(slog.DiscardHandler), 0, 3)
	in.passthrough = true
	tl.leavesStill.Store(apple)
	dir := t.TempDir()
	list := "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n"
	for i, d := range []string{"2", "2", "2"} {
		list += fmt.Sprintf("#EXTINF:%s,\n%d.ts\n", d, i)
	}
	for i := range 5 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.ts", i)), []byte("picture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	origin := &fileRelayOrigin{dir: dir, playlist: []byte(list)}
	in.origin = origin
	if ok, err := in.step(t.Context()); !ok || err != nil {
		t.Fatalf("opening: %v %v", ok, err)
	}
	origin.playlist = []byte(list + "#EXTINF:4,\n3.ts\n#EXTINF:2,\n4.ts\n")
	if apple {
		var oversize *passthroughOversize
		if _, err := in.step(t.Context()); !errors.As(err, &oversize) || in.lastMSN != 2 || len(tl.window)+len(tl.pending) != 3 {
			t.Fatalf("the longer segment was listed: %v, at %d", err, in.lastMSN)
		}
		return
	}
	if ok, err := in.step(t.Context()); !ok || err != nil || in.lastMSN != 4 || in.skipped != 0 || in.gapNext {
		t.Fatalf("the longer segment did not go out: %v %v, at %d", ok, err, in.lastMSN)
	}
}
