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

type reportingEncoder struct {
	*lateEncoder
	started  time.Time
	advances bool
}

func (e *reportingEncoder) Progress() transcode.Progress {
	elapsed := time.Since(e.started)
	if !e.advances {
		return transcode.Progress{}
	}
	return transcode.Progress{Frame: int64(elapsed / (200 * time.Millisecond)), Updated: time.Now(), OutTime: elapsed / 5}
}

// The converter's playlist blocks for 30 seconds. Meanwhile the provider
// has already handed the converter multiple whole groups of pictures.
func TestReplacementEncoderNeedsPictureProgress(t *testing.T) {
	for _, slow := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s := &Service{ctx: ctx, o: Options{Logger: slog.New(slog.DiscardHandler), Now: time.Now}}
			s.setTranscoder(&workingEncoder{})
			ss := &session{ctx: ctx, ready: true, info: SessionInfo{ID: "silent", Channel: Channel{ID: directChannelPrefix + "1", Kind: "iptv"}}}
			g := &inputGrant{ctx: ctx, hls: &hlsInput{}, cancel: func() {}, resources: map[string]*relayResource{"0": {name: "input.ts"}}}
			s.inputRelay.health.Store(ss, g)
			s.inputRelay.bySess = map[*session]*inputGrant{ss: g}
			info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 640, Height: 360}}}
			dec := core.Decision{Container: transcode.ContainerMPEGTS, VideoCodec: "h264", AudioCopy: true}
			p := s.newRelayProducer(ss, info, ss.caps, dec, relaySegment)
			p.tl.slates = func(slateProfile) *slateClip { return &slateClip{ext: "ts", dur: relaySegment, data: slateTS(0)} }
			p.tl.ingestBatch([]*ownedSegment{{dur: relaySegment, ext: "ts"}, {dur: relaySegment, ext: "ts"}, {dur: relaySegment, ext: "ts"}})
			encoder := &reportingEncoder{lateEncoder: &lateEncoder{closed: make(chan struct{})}, started: time.Now(), advances: slow}
			if slow {
				encoder.first = time.Now().Add(22 * time.Second)
			}
			if err := p.adopt("encoder", encoder, func() {}, info, dec, relaySegment, false); err != nil {
				t.Fatal(err)
			}
			p.escalated = true
			lease := s.runRelay(ss, p)
			defer lease.release()
			seconds := 12
			if slow {
				seconds = 24
			}
			for range seconds {
				g.hls.mu.Lock()
				g.hls.given = append(g.hls.given, hlsGiven{time.Now(), time.Second})
				g.hls.mu.Unlock()
				g.snap.Store(&healthSnap{h: UpstreamHealth{Kind: "hls", Connected: true}})
				time.Sleep(time.Second)
			}
			synctest.Wait()
			select {
			case <-encoder.closed:
				if slow {
					t.Fatal("a slow converter was retired while making pictures")
				}
			default:
				if !slow {
					t.Fatal("12 seconds of input, no encoded frame, viewer still waiting")
				}
			}
		})
	}
}

type readerDuringStart struct {
	workingEncoder
	open func()
}

func (e *readerDuringStart) StartHLS(context.Context, core.HLSRequest) (core.HLSSession, error) {
	e.open()
	time.Sleep(time.Millisecond) // adoption is later on the virtual clock
	return &reportingEncoder{lateEncoder: &lateEncoder{closed: make(chan struct{})}}, nil
}

func TestReplacementCountsItsOwnTSReader(t *testing.T) {
	for _, sends := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			s := &Service{ctx: ctx, o: Options{Logger: slog.New(slog.DiscardHandler), Now: time.Now}}
			ss := &session{ctx: ctx, ready: true, info: SessionInfo{ID: "replace", Channel: Channel{ID: directChannelPrefix + "1", Kind: "iptv"}}}
			tap := &upstreamTap{active: map[*tapReader]struct{}{}, marks: []tsMark{{off: 100, clock: 10 * tsClockHz}}}
			g := &inputGrant{ctx: ctx, tap: tap, resources: map[string]*relayResource{"0": {name: "input.ts"}}}
			s.inputRelay.health.Store(ss, g)
			s.inputRelay.bySess = map[*session]*inputGrant{ss: g}
			reader := func() { tap.active[&tapReader{g: g, began: time.Now(), pictureAt: time.Now(), off: 100}] = struct{}{} }
			reader() // the old encoder is still receiving pictures
			time.Sleep(time.Millisecond)
			s.setTranscoder(&readerDuringStart{open: func() {
				if sends {
					reader()
				}
			}})
			info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 640, Height: 360}}}
			dec := core.Decision{Container: transcode.ContainerMPEGTS, VideoCodec: "h264", AudioCopy: true}
			p := s.newRelayProducer(ss, info, ss.caps, dec, relaySegment)
			defer p.close()
			p.tl.window = []*ownedSegment{{dur: relaySegment, ext: "ts"}}
			if err := p.start(ctx, info, dec, relaySegment, false, false); err != nil {
				t.Fatal(err)
			}
			_, err := p.step(ctx, p.ingest)
			if (err == errSilentReplacement) != sends || (!sends && err != nil) {
				t.Fatalf("replacement got pictures %t, watchdog returned %v", sends, err)
			}
		})
	}
}

// Synthetic producers are already open when the fixture hands them over.
func (p *relayProducer) adopt(id string, hls core.HLSSession, cancel context.CancelFunc, info core.MediaInfo, dec core.Decision, cut time.Duration, discard bool) error {
	return p.adoptLaunch(relayLaunch{id, hls, cancel, time.Now()}, info, dec, cut, discard)
}
