package livetv

import (
	"context"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/transcode"
)

// pacedDecoder delivers pictures in real time from first until last, as many at
// once as burst says, and is silent after them.
type pacedDecoder struct {
	at, last, step time.Duration
	burst          int
	ends           bool
}

func (d *pacedDecoder) Next(ctx context.Context) (transcode.RawFrame, error) {
	if d.at > d.last {
		if d.ends {
			return transcode.RawFrame{}, io.EOF
		}
		<-ctx.Done()
		return transcode.RawFrame{}, ctx.Err()
	}
	if d.burst--; d.burst < 0 && !sleepCtx(ctx, d.step) {
		return transcode.RawFrame{}, ctx.Err()
	}
	d.at += d.step
	return transcode.RawFrame{SourcePTS: d.at - d.step, SourcePTSValid: true}, nil
}

func (d *pacedDecoder) Close() error { return nil }

// Some providers start their clock at zero for every connection. What comes then
// was not on air before, although its times were. What a playlist or a line only
// repeats was.
func TestAClockStartedAnewIsNewMedia(t *testing.T) {
	const step = 40 * time.Millisecond
	const live = 10 * time.Minute
	for name, tc := range map[string]struct {
		watched     time.Duration
		kind        string
		first, last time.Duration // what an opening brings
		burst       int
		ends        bool
		err         error
		opening     int // the one that is on air; 0 for none
	}{
		"clock at zero, 20 s watched":  {20 * time.Second, "ts", 0, live, 0, false, errSteadyFirstFrame, 2},
		"clock at zero, 60 s watched":  {time.Minute, "ts", 0, live, 0, false, errSteadyFirstFrame, 2},
		"clock at zero, 100 s watched": {100 * time.Second, "ts", 0, live, 0, false, errSteadyFirstFrame, 2},
		"the channel gave it up":       {time.Minute, "ts", 0, live, 0, false, errDecoderStalled, 2},
		"clock goes on":                {time.Minute, "ts", 58 * time.Second, live, 50, false, errSteadyFirstFrame, 1},
		"a playlist stands still":      {time.Minute, "hls", 30 * time.Second, time.Minute, 0, false, errSteadyFirstFrame, 0},
		"a playlist begins again":      {time.Minute, "hls", 0, live, 0, false, errSteadyFirstFrame, 0},
		"a line repeats its end":       {time.Minute, "ts", 50 * time.Second, time.Minute, 250, false, errSteadyFirstFrame, 0},
		"a line repeats and ends":      {time.Minute, "ts", 57 * time.Second, time.Minute, 0, true, io.EOF, 0},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &Service{ctx: t.Context(), o: Options{Now: time.Now}}
				s.history.s = s
				one := StreamSource{ID: "one", URL: "http://provider.test/one.ts", Enabled: true}
				p := &providerBroadcastPlanner{s: s, channel: Channel{ID: "c", StreamSources: []StreamSource{one}}, firstAired: true,
					ladder: newSteadyLadder(), lastAired: map[string]time.Duration{one.ID: tc.watched, "other": time.Hour}}
				for opening := 1; opening <= 3; opening++ {
					d := &providerBroadcastDecoder{decoder: &pacedDecoder{at: tc.first, last: tc.last, step: step, burst: tc.burst, ends: tc.ends},
						planner: p, sourceID: one.ID, ready: func() {}, frame: step, started: time.Now(), firstFrame: 4 * time.Second,
						inputHealth: func() UpstreamHealth { return UpstreamHealth{Kind: tc.kind} }}
					frame, err := d.Next(t.Context())
					if err == nil {
						if opening != tc.opening {
							t.Fatalf("opening %d is on air with %s", opening, frame.SourcePTS)
						}
						d.Aired(frame)
						if p.clockAnew[one.ID] {
							t.Fatal("still taken as it comes")
						}
						if _, err := d.Next(t.Context()); err != nil {
							t.Fatal(err)
						}
						return
					}
					if err != tc.err && tc.err != errDecoderStalled {
						t.Fatal(err)
					}
					p.attempt = &steadyAttempt{src: one, link: &steadyLink{ss: &session{}}, decoder: d}
					p.failed(tc.err)
					(&providerBroadcastDecoder{planner: p, sourceID: "other"}).Aired(transcode.RawFrame{SourcePTS: time.Hour, SourcePTSValid: true})
					if p.lastAired[one.ID] != tc.watched {
						t.Fatal("what was on air is forgotten")
					}
				}
				if tc.opening != 0 {
					t.Fatal("never on air again")
				}
			})
		})
	}
}

// A fresh TS connection restarted at zero while the backup is down. Its
// live edge advances well below the old clock, not just the reader's PTS.
func TestFreshTransportClockDoesNotCostAnotherOpening(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const step = 40 * time.Millisecond
		p := &providerBroadcastPlanner{s: &Service{}, lastAired: map[string]time.Duration{"primary": time.Minute}}
		src := &pacedDecoder{last: 2 * time.Minute, step: step}
		d := &providerBroadcastDecoder{decoder: src, planner: p, sourceID: "primary", ready: func() {}, frame: step, started: time.Now(), firstFrame: steadyFirstFrameRejoin,
			inputHealth: func() UpstreamHealth {
				return UpstreamHealth{Kind: "ts", LiveSocket: true, Connected: true, EdgePTS: int64(src.at) * tsClockHz / int64(time.Second)}
			}}
		f, err := d.Next(t.Context())
		if err != nil || f.SourcePTS >= steadyFirstFrameRejoin {
			t.Fatalf("lost a working connection: %s %v", f.SourcePTS, err)
		}
	})
}
