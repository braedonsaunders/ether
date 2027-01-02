package livetv

import (
	"context"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// The input already holds a continuous 13s group immediately after
// the first 3 cuts. The viewer must not run out before the handoff.
func TestBufferedLongGroupChangesBeforePlaybackRunsDry(t *testing.T) {
	checkBufferedGap(t, false)
}

func TestBufferedTimestampJumpDoesNotConvert(t *testing.T) {
	checkBufferedGap(t, true)
}

func checkBufferedGap(t *testing.T, jump bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := &Service{ctx: ctx, o: Options{Logger: slog.New(slog.DiscardHandler), Now: time.Now}}
		s.setTranscoder(&workingEncoder{})
		ss := &session{ctx: ctx, ready: true, info: SessionInfo{ID: "buffered", Channel: Channel{ID: directChannelPrefix + "1", Kind: "iptv"}}}
		tap, feed := keyStartTap()
		gen := &tsGen{cc: map[int]byte{}, gop: 1 << 30, dts: 900000}
		for f := range 20 * 25 {
			if jump && f > 150 && f < 475 {
				gen.dts += 3600
				continue
			}
			gen.frame = 1
			if f == 0 || f == 50 || f == 100 || f == 150 || f == 475 {
				gen.frame = 0
			}
			feed(gen.next())
		}
		g := &inputGrant{ctx: ctx, cancel: func() {}, tap: tap, resources: map[string]*relayResource{"0": {name: "input.ts"}}}
		g.snap.Store(&healthSnap{h: UpstreamHealth{Kind: "ts", Connected: true, LiveSocket: true}})
		s.inputRelay.health.Store(ss, g)
		s.inputRelay.bySess = map[*session]*inputGrant{ss: g}
		info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}}
		dec := core.Decision{VideoCopy: true, AudioCopy: true, Container: transcode.ContainerMPEGTS}
		p := s.newRelayProducer(ss, info, ss.caps, dec, relaySegment)
		p.tl.slates = func(slateProfile) *slateClip { return &slateClip{ext: "ts", dur: relaySegment, data: slateTS(0)} }
		feedCopy := &scriptedCopy{start: time.Now(), cuts: []float64{2, 2, 2, 13}, ext: "ts"}
		if jump {
			// The clock jumped, so the next full picture came at once.
			feedCopy.after = map[int]float64{3: 0.04}
			feedCopy.cuts = append(feedCopy.cuts, 2, 2, 2, 2)
		}
		if err := p.adopt("copy", feedCopy, func() {}, info, dec, relaySegment, false); err != nil {
			t.Fatal(err)
		}
		tap.mu.Lock()
		for _, m := range tap.marks {
			if m.key {
				rd := tap.addReaderLocked(g, m.entry)
				rd.off = tap.written
				break
			}
		}
		tap.mu.Unlock()
		if ok, err := p.ingest.step(ctx); err != nil || !ok {
			t.Fatal(err)
		}
		if n := p.nextPiece(); jump {
			if n != nil && n.gap > relayCopyTargetLimit {
				t.Fatalf("clock jump counted as continuous media: %+v", n)
			}
		} else if n == nil || n.gap <= relayCopyTargetLimit {
			t.Fatalf("fixture has no long group: %+v", n)
		}
		lease := s.runRelay(ss, p)
		defer lease.release()
		time.Sleep(6 * time.Second)
		synctest.Wait()
		p.mu.Lock()
		copied := p.dec.VideoCopy
		p.mu.Unlock()
		if copied != jump || p.tl.slateRunCount() > 0 {
			t.Fatalf("six seconds exhausted, copied %t, reconnects %d", copied, p.tl.slateRunCount())
		}
	})
}
