package livetv

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// lateEncoder answers for its playlist as a new encoder does: at its first
// segment, or with a failure after 30 s without one.
type lateEncoder struct {
	core.HLSSession
	first  time.Time // zero: it never brings one
	closed chan struct{}
}

func (e *lateEncoder) Close() error { close(e.closed); return nil }
func (e *lateEncoder) ServeSegment(w http.ResponseWriter, _ *http.Request, n int) {
	fmt.Fprintf(w, "encoded-%d", n)
}
func (e *lateEncoder) ServePlaylist(w http.ResponseWriter, r *http.Request) {
	wait := 30 * time.Second
	if !e.first.IsZero() {
		wait = max(0, time.Until(e.first))
	}
	if !sleepCtx(r.Context(), wait) || e.first.IsZero() {
		http.Error(w, "live playlist unavailable", http.StatusServiceUnavailable)
		return
	}
	fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n")
	for i := range int(time.Since(e.first)/(2*time.Second)) + 1 {
		fmt.Fprintf(w, "#EXTINF:2,\n%05d.ts\n", i)
	}
}

// runningFeed is a channel output that has published since it began.
type runningFeed struct {
	fakeSteadyFeed
	began time.Time
	dead  bool
}

func (f *runningFeed) Playlist(context.Context) ([]byte, error) {
	if f.dead {
		return nil, errors.New("the output ended")
	}
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n")
	for i := range int(time.Since(f.began)/(2*time.Second)) + 2 {
		fmt.Fprintf(&b, "#EXTINF:2,\n%d.ts\n", i)
	}
	return []byte(b.String()), nil
}

// A copy goes over to an encoder that brings nothing, and the channel's shared
// output is ready beside it. The viewer goes on with that one at once. The loop
// used to wait for the encoder, and the channel ended or stood for half a minute.
func TestAReadyOutputEndsTheWaitForASilentEncoder(t *testing.T) {
	for _, tc := range []struct {
		name    string
		first   time.Duration // when the encoder brings its first segment; 0 never
		offer   time.Duration // when the shared output is ready
		dead    bool          // it has ended by the time it is looked at
		want    string        // whose segments the viewer goes on with
		height  int           // of the source; 0 is one the output has room for
		retired bool          // the encoder is given up
		unused  bool          // the output is given back
	}{
		{name: "a silent encoder", offer: time.Second, want: "steady-", retired: true},
		{name: "an output that is ready before the encoder", offer: 0, want: "steady-", retired: true},
		{name: "an output that has ended again", first: 3 * time.Second, offer: time.Second, dead: true, want: "encoded-", unused: true},
		{name: "a silent encoder of a 4K channel", offer: time.Second, height: 2160, want: "steady-", retired: true},
		{name: "a 4K channel whose encoder works", first: 3 * time.Second, offer: time.Second, height: 2160, want: "encoded-", unused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				s := &Service{ctx: ctx, o: Options{Logger: slog.New(slog.DiscardHandler), Now: time.Now}}
				s.setTranscoder(&brokenEncoder{})
				ss := &session{ctx: ctx, ready: true, info: SessionInfo{ID: "silent", Channel: Channel{ID: directChannelPrefix + "1", Kind: "iptv"}}}
				g := &inputGrant{ctx: ctx, cancel: func() {}}
				g.snap.Store(&healthSnap{h: UpstreamHealth{Kind: "ts", Connected: true, LiveSocket: true}})
				s.inputRelay.health.Store(ss, g)
				s.inputRelay.bySess = map[*session]*inputGrant{ss: g}
				info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: tc.height * 16 / 9, Height: tc.height}}}
				dec := core.Decision{Container: transcode.ContainerMPEGTS, VideoCopy: true, AudioCopy: true}
				p := s.newRelayProducer(ss, info, ss.caps, dec, 2*time.Second)
				p.tl.slates = func(slateProfile) *slateClip {
					return &slateClip{ext: "ts", dur: 2 * time.Second, data: slateTS(0)}
				}
				if err := p.adopt("copy", &scriptedCopy{start: time.Now(), cuts: []float64{2, 2, 2, 2}, ext: "ts"}, func() {}, info, dec, 2*time.Second, true); err != nil {
					t.Fatal(err)
				}
				// The run loop changes producers itself, so what the copy brought
				// and the change to the encoder stand before it begins.
				time.Sleep(2100 * time.Millisecond)
				if progress, err := p.ingest.step(ctx); err != nil || !progress {
					t.Fatalf("the copy brought nothing: %v", err)
				}

				encoder := &lateEncoder{closed: make(chan struct{})}
				if tc.first > 0 {
					encoder.first = time.Now().Add(tc.first)
				}
				dec.VideoCopy = false
				p.tl.producerChanging()
				feed := &runningFeed{began: time.Now(), dead: tc.dead}
				offer := func() {
					p.mu.Lock()
					defer p.mu.Unlock()
					p.steadyLesser = aboveSteady(info.Video())
					p.offerSteadyLocked(feed, "damage")
				}
				if tc.offer == 0 {
					offer()
				}
				if err := p.adopt("encoder", encoder, func() {}, info, dec, 2*time.Second, false); err != nil {
					t.Fatal(err)
				}
				p.mu.Lock()
				p.escalated = true
				p.mu.Unlock()
				lease := s.runRelay(ss, p)
				defer lease.release()
				if tc.offer > 0 {
					time.Sleep(tc.offer)
					offer()
				}
				p.wantSteady(ctx, "stall") // while this one is ready, no other is asked for
				p.mu.Lock()
				if tc.height > 0 && (p.steadyReady != feed || p.steadyBusy) {
					t.Error("a second output was asked for beside the one that is ready")
				}
				p.mu.Unlock()
				time.Sleep(20 * time.Second)
				synctest.Wait()

				p.tl.mu.Lock()
				got, cards, failed := 0, 0, p.tl.recoveryFailed
				for _, seg := range p.tl.window {
					switch {
					case strings.HasPrefix(string(seg.data), tc.want):
						got++
					case seg.slate:
						cards++
					}
				}
				p.tl.mu.Unlock()
				if got < 5 || (cards != 0 && !(tc.height > 0 && tc.retired && cards == 1)) || failed != nil {
					t.Errorf("%d segments of %q, %d of the reconnect screen, failed: %v", got, tc.want, cards, failed)
				}
				select {
				case <-encoder.closed:
					if !tc.retired {
						t.Error("the encoder was given up for an output that had ended")
					}
				default:
					if tc.retired {
						t.Error("the silent encoder still runs")
					}
				}
				feed.mu.Lock()
				defer feed.mu.Unlock()
				if feed.closed != tc.unused {
					t.Errorf("shared output closed = %v", feed.closed)
				}
			})
		})
	}
}
