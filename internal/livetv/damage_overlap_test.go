package livetv

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// The stand-in source sends nothing for a while and then that much picture at once, as
// many of the copy's pieces as burst says. The picture at media time t is there at
// sourceAt(t).
func (e *burstSource) sourceAt(t time.Duration) time.Time {
	return e.start.Add(t.Truncate(time.Duration(e.burst) * e.cut))
}

// The encoder's pieces are two seconds, whatever the copy's are.
const burstEncoderCut = 2 * time.Second

// burstSource is the copy of that source and the encoder that takes over from it. The
// pieces of both are named after the stretch of the source they hold, in milliseconds.
type burstSource struct {
	decisionTranscoder
	g       *inputGrant
	start   time.Time
	cut     time.Duration // the length of the copy's pieces
	burst   int           // pieces of the copy that come at once
	damaged map[int]bool
	warmUp  time.Duration // until the encoder has its first piece; 0 it never has one
	pace    time.Duration // the least between two pieces of the encoder; 0 is none
	lag     time.Duration // how far the encoder's pieces come behind the copy's
	broken  bool          // the encoder's list can't be had
	anew    int           // how many of the encoders are started anew after a while
	// real is a sound piece of picture the copy's pieces carry, for a check that
	// decodes them; decoder is the program that does.
	real    []byte
	decoder string

	mu         sync.Mutex
	torn       int64
	encoders   []*burstPieces
	copyClosed time.Time
	decision   core.Decision
	joinedAt   *pieceStart
	// copyTaken and convTaken are when the copy's last piece and the encoder's first
	// one were taken for the list.
	copyTaken, convTaken time.Time
}

type burstPieces struct {
	core.HLSSession
	src     *burstSource
	encoder bool
	first   time.Duration // where in the source the encoder begins
	number  int           // of the encoder, from 1
	started time.Time
	listed  time.Time // when the first list with a piece went out
	closed  time.Time
}

func (e *burstSource) StartHLS(_ context.Context, req core.HLSRequest) (core.HLSSession, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if req.Decision.VideoCopy {
		return &burstPieces{src: e, started: time.Now()}, nil
	}
	join := e.g.joinAt.Load()
	var first time.Duration
	if join != nil {
		// The input's store says where this reader begins, as it does for ffmpeg.
		join.tap.mu.Lock()
		off := join.tap.joinLocked(e.g, "")
		for _, m := range join.tap.marks {
			if m.entry == off {
				first = tsTime(m.clock - join.tap.marks[0].clock)
			}
		}
		join.tap.mu.Unlock()
	} else {
		for !e.sourceAt(first).After(time.Now()) {
			first += e.cut
		}
	}
	p := &burstPieces{src: e, encoder: true, first: first, number: len(e.encoders) + 1, started: time.Now()}
	e.encoders = append(e.encoders, p)
	e.decision, e.joinedAt = req.Decision, join
	return p, nil
}

func (e *burstSource) FFmpegPath() string { return e.decoder }

// pieceName is what a piece of the stand-in says it is.
func pieceName(data []byte) string {
	for _, prefix := range []string{"cut-", "conv-"} {
		if _, rest, ok := strings.Cut(string(data), prefix); ok {
			name, _, _ := strings.Cut(rest, "|")
			return prefix + name
		}
	}
	return ""
}

// Runs says, as a session does, that its encoder has been started a second time.
func (p *burstPieces) Runs() int {
	if p.encoder && p.number <= p.src.anew && time.Since(p.started) > p.src.warmUp {
		return 2
	}
	return 1
}

func (p *burstPieces) Close() error {
	p.src.mu.Lock()
	defer p.src.mu.Unlock()
	if p.encoder {
		if p.closed.IsZero() {
			p.closed = time.Now()
		}
	} else if p.src.copyClosed.IsZero() {
		p.src.copyClosed = time.Now()
	}
	return nil
}

func (p *burstPieces) ServePlaylist(w http.ResponseWriter, _ *http.Request) {
	p.src.mu.Lock()
	defer p.src.mu.Unlock()
	if p.encoder && p.src.broken {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	cut := p.src.cut
	if p.encoder {
		cut = burstEncoderCut
	}
	fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:%.0f\n#EXT-X-MEDIA-SEQUENCE:0\n", math.Ceil(cut.Seconds()))
	for i := 0; ; i++ {
		at := p.src.sourceAt(p.first + time.Duration(i)*cut)
		if p.encoder {
			if p.src.warmUp == 0 {
				return
			}
			at = later(at.Add(p.src.lag), p.started.Add(p.src.warmUp+time.Duration(i)*p.src.pace))
		}
		if at.After(time.Now()) {
			return
		}
		if p.encoder && p.listed.IsZero() {
			p.listed = time.Now()
		}
		fmt.Fprintf(w, "#EXTINF:%.3f,\n%05d.ts\n", cut.Seconds(), i)
	}
}

func (p *burstPieces) ServeSegment(w http.ResponseWriter, _ *http.Request, n int) {
	p.src.mu.Lock()
	switch {
	case !p.encoder:
		p.src.copyTaken = time.Now()
	case p.src.convTaken.IsZero():
		p.src.convTaken = time.Now()
	}
	p.src.mu.Unlock()
	name, cut := "cut", p.src.cut
	if p.encoder {
		name, cut = "conv", burstEncoderCut
	} else if p.src.damaged[n] {
		// Packets of this piece's picture are missing in the input.
		p.src.mu.Lock()
		p.src.torn++
		p.src.g.snap.Store(&healthSnap{h: UpstreamHealth{Kind: "ts", Connected: true, LiveSocket: true, torn: p.src.torn}})
		p.src.mu.Unlock()
	}
	from := p.first + time.Duration(n)*cut
	label := fmt.Sprintf("%s-%d-%d", name, from.Milliseconds(), (from + cut).Milliseconds())
	if p.encoder || p.src.real == nil {
		fmt.Fprint(w, label)
		return
	}
	// The picture, and a stuffing packet that names the piece and says if it is broken.
	if p.src.damaged[n] {
		label += "|bad"
	}
	stuffing := append([]byte{0x47, 0x1f, 0xff, 0x10}, label+"|"...)
	_, _ = w.Write(slices.Concat(p.src.real, stuffing, make([]byte, tsPacket-len(stuffing))))
}

// burstTap is the input's store with a full picture every two seconds and the copy
// reading it, so the producer can tell where the piece after the copied ones begins.
func burstTap(g *inputGrant, cut time.Duration) {
	const second = 25
	every := int(cut * second / time.Second)
	gen := &tsGen{cc: map[int]byte{}, gop: 1 << 30, dts: 900000}
	tap, feed := keyStartTap()
	tap.ring = make([]byte, 1<<22)
	for f := range 120 * second {
		gen.frame = 1
		if f%every == 0 {
			gen.frame = 0
		}
		feed(gen.next())
	}
	g.tap = tap
	tap.mu.Lock()
	defer tap.mu.Unlock()
	for _, m := range tap.marks {
		if m.key {
			copied := tap.addReaderLocked(g, m.entry)
			copied.off = tap.written
			return
		}
	}
}

// A copied channel whose picture stays damaged is converted. The copy goes on until the
// encoder has caught up with it, and no piece is lost or comes twice, which is what a
// recording of the channel keeps. Where the copy's pieces are no multiple of the
// encoder's, the change misses or repeats at most half an encoder's piece. An encoder that fails or does not catch up leaves the
// channel a copy, and is not tried again and again.
func TestADamagedCopyPlaysOnUntilTheEncoderHasCaughtUp(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cut       time.Duration // of the copy's pieces; 0 is two seconds
		slack     time.Duration // the most the change may repeat or miss
		burst     int
		warmUp    time.Duration
		pace      time.Duration
		within    time.Duration // the latest the copy may end after the encoder's start
		lag       time.Duration // of the encoder behind the copy; 0 is half a second
		stands    time.Duration // the longest the list may get nothing new at the change
		broken    bool
		dies      bool
		apple     bool // an Apple TV plays it, and one piece is damaged
		anew      int  // encoders that are started anew
		converted bool
	}{
		{name: "ten seconds at once", burst: 5, warmUp: 3300 * time.Millisecond, converted: true},
		{name: "a source without gaps", burst: 1, warmUp: 3300 * time.Millisecond, within: 6 * time.Second, stands: 3 * time.Second, converted: true},
		{name: "an encoder that never draws level", burst: 1, warmUp: 3300 * time.Millisecond, lag: 2500 * time.Millisecond, stands: 5 * time.Second, converted: true},
		{name: "copy pieces of 3.2 seconds", cut: 3200 * time.Millisecond, slack: time.Second, burst: 1, warmUp: 3300 * time.Millisecond, converted: true},
		{name: "copy pieces of 3.2 seconds, three at once", cut: 3200 * time.Millisecond, slack: time.Second, burst: 3, warmUp: 3300 * time.Millisecond, converted: true},
		{name: "a player that does not get over a damaged piece", apple: true, burst: 1, warmUp: 3300 * time.Millisecond, converted: true},
		{name: "the encoder is slower than the channel", burst: 1, warmUp: 3300 * time.Millisecond, pace: 3300 * time.Millisecond},
		{name: "the encoder is started anew once", burst: 1, warmUp: 3300 * time.Millisecond, anew: 1, converted: true},
		{name: "every encoder is started anew", burst: 1, warmUp: 3300 * time.Millisecond, anew: 2},
		{name: "the encoder never has a piece", burst: 5},
		{name: "the encoder fails", burst: 5, warmUp: time.Second, broken: true},
		{name: "the source dies while the encoder starts", burst: 5, dies: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var real []byte
			var decoder string
			if tc.apple {
				if runtime.GOOS == "windows" {
					t.Skip("the stand-in for ffmpeg is a shell script")
				}
				real = describedOnce(t, "h264", false)[0]
				decoder = filepath.Join(t.TempDir(), "ffmpeg")
				if err := os.WriteFile(decoder, []byte("#!/bin/sh\nif grep -q '|bad'; then echo 'error while decoding MB 1 1' >&2; echo 'error while decoding MB 2 2' >&2; fi\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			synctest.Test(t, func(t *testing.T) {
				cut := tc.cut
				if cut == 0 {
					cut = 2 * time.Second
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				g := &inputGrant{ctx: ctx, cancel: func() {}, reserve: 12 * time.Second}
				lag := tc.lag
				if lag == 0 {
					lag = 500 * time.Millisecond
				}
				src := &burstSource{anew: tc.anew, lag: lag, g: g, start: time.Now(), cut: cut, burst: tc.burst, warmUp: tc.warmUp, pace: tc.pace, broken: tc.broken,
					damaged: map[int]bool{10: true, 11: true, 12: true, 40: true, 41: true, 42: true}, real: real, decoder: decoder}
				var caps core.ClientCaps
				if tc.apple {
					src.damaged = map[int]bool{10: true}
					caps = core.ClientCaps{Protocol: "plex", Product: "Plex for Apple TV", Platform: "tvOS"}
				}
				var log lockedBuffer
				s := &Service{ctx: ctx, o: Options{Logger: slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})), Now: time.Now}}
				s.setTranscoder(src)
				ss := &session{ctx: ctx, ready: true, info: SessionInfo{ID: "damaged", Channel: Channel{ID: directChannelPrefix + "1", Kind: "iptv"}}}
				g.snap.Store(&healthSnap{h: UpstreamHealth{Kind: "ts", Connected: true, LiveSocket: true}})
				s.inputRelay.health.Store(ss, g)
				g.resources = map[string]*relayResource{"0": {name: "input.ts"}}
				s.inputRelay.bySess = map[*session]*inputGrant{ss: g}
				info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080}, {Type: "audio", Codec: "ac3"}}}
				dec := core.Decision{Container: transcode.ContainerMPEGTS, VideoCopy: true, AudioCopy: true}
				p := s.newRelayProducer(ss, info, caps, dec, cut)
				p.tl.slates = func(slateProfile) *slateClip {
					return &slateClip{ext: "ts", dur: 2 * time.Second, data: slateTS(0)}
				}
				copying := &burstPieces{src: src, started: time.Now()}
				if err := p.adopt("copied", copying, func() {}, info, dec, cut, true); err != nil {
					t.Fatal(err)
				}
				burstTap(g, cut)
				lease := s.runRelay(ss, p)
				defer lease.release()

				// What a recording of the channel gets: every piece, as it comes.
				got := map[int64]string{}
				collect := func() {
					p.tl.mu.Lock()
					defer p.tl.mu.Unlock()
					for _, seg := range slices.Concat(p.tl.history, p.tl.window) {
						if !seg.slate && len(seg.data) > 0 {
							got[seg.seq] = pieceName(seg.data)
						}
					}
				}
				if tc.dies {
					time.Sleep(23 * time.Second)
					g.snap.Store(&healthSnap{h: UpstreamHealth{Kind: "ts", Failed: true, Stalled: true, DataAge: 5 * time.Second}})
					time.Sleep(3 * time.Second)
					src.mu.Lock()
					defer src.mu.Unlock()
					if len(src.encoders) == 0 || src.encoders[0].closed.IsZero() {
						t.Errorf("the encoder of the dead input still runs:\n%s", log.String())
					}
					if !strings.Contains(log.String(), `reason="input failed"`) {
						t.Errorf("the channel did not go on to another input:\n%s", log.String())
					}
					return
				}
				for until := src.start.Add(75 * time.Second); time.Now().Before(until); time.Sleep(200 * time.Millisecond) {
					collect()
				}
				var pieces []string
				seqs := make([]int64, 0, len(got))
				for seq := range got {
					seqs = append(seqs, seq)
				}
				slices.Sort(seqs)
				for _, seq := range seqs {
					pieces = append(pieces, got[seq])
				}

				var end int64
				for i, piece := range pieces {
					_, span, _ := strings.Cut(piece, "-")
					a, b, _ := strings.Cut(span, "-")
					from, err := strconv.ParseInt(a, 10, 64)
					to, err2 := strconv.ParseInt(b, 10, 64)
					if err != nil || err2 != nil {
						t.Fatalf("a piece is %q: %v", piece, pieces)
					}
					if off := time.Duration(from-end) * time.Millisecond; off != 0 {
						t.Logf("before %s: %s of picture (negative: repeated, positive: missing)", piece, off)
						changes := i > 0 && strings.HasPrefix(piece, "conv-") && strings.HasPrefix(pieces[i-1], "cut-")
						if !changes || off.Abs() > tc.slack {
							t.Errorf("%s of picture off before %s: %v", off, piece, pieces)
							break
						}
					}
					end = to
				}
				if end < 60000 {
					t.Errorf("only %d ms of the source reached the recording", end)
				}
				src.mu.Lock()
				defer src.mu.Unlock()
				want := 1
				if tc.anew > 0 {
					want = 2
				}
				if len(src.encoders) != want {
					t.Fatalf("%d encoders were started, want %d:\n%s", len(src.encoders), want, log.String())
				}
				enc := src.encoders[want-1]
				p.mu.Lock()
				escalated, asked := p.escalated, p.steadyBusy || p.steady != nil || !p.steadyRetryAt.IsZero()
				p.mu.Unlock()
				if asked {
					t.Error("Steady was asked as well")
				}
				if !src.decision.AudioCopy || src.decision.Container != transcode.ContainerMPEGTS {
					t.Errorf("the encoder changes what the player gets: %+v", src.decision)
				}
				if tc.apple {
					// The encoder begins with the piece that was kept back.
					if enc.first != 20*time.Second || slices.Contains(pieces, "cut-20000-22000") || !slices.Contains(pieces, "conv-20000-22000") {
						t.Errorf("the encoder began at %s: %v", enc.first, pieces)
					}
				}
				if src.joinedAt == nil {
					t.Error("the encoder was not told to begin with the next piece")
				}
				if escalated != tc.converted {
					t.Errorf("converted %t, want %t", escalated, tc.converted)
				}
				if !tc.converted {
					if !src.copyClosed.IsZero() {
						t.Errorf("the copy was ended after %s", src.copyClosed.Sub(src.start))
					}
					if enc.closed.IsZero() || enc.closed.Sub(enc.started) > 31*time.Second {
						t.Errorf("the encoder was given up after %s", enc.closed.Sub(enc.started))
					}
					return
				}
				// The player that may get no damaged piece does not wait with the copy.
				if src.copyClosed.IsZero() || enc.listed.IsZero() || !tc.apple && src.copyClosed.Before(enc.listed) {
					t.Errorf("the copy was ended at %s, the encoder's first piece came at %s", src.copyClosed.Sub(src.start), enc.listed.Sub(src.start))
				}
				stood := src.convTaken.Sub(src.copyTaken)
				t.Logf("the list got nothing new for %s at the change", stood)
				if tc.stands > 0 && stood > tc.stands {
					t.Errorf("the list stood still for %s", stood)
				}
				if !strings.Contains(log.String(), "owned live timeline changes producer") || !tc.apple && !strings.Contains(log.String(), "began_there=true") {
					t.Errorf("the change is not in the log:\n%s", log.String())
				}
				if took := src.copyClosed.Sub(enc.started); tc.within > 0 && took > tc.within {
					t.Errorf("the change came %s after the encoder's start", took)
				}
				if !strings.HasPrefix(pieces[len(pieces)-1], "conv-") {
					t.Errorf("the recording ends with %s", pieces[len(pieces)-1])
				}
			})
		})
	}
}
