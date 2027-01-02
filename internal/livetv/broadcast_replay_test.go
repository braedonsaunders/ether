package livetv

import (
	"bytes"
	"context"
	"io"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/transcode"
)

// Read video timestamps out of the same transport packets the tap commits.
// No decoder or socket timing depends on the machine running the test.
type replayReader struct {
	tap  *upstreamTap
	rd   *tapReader
	gen  *tsGen
	off  int64
	body *bytes.Reader
}

func (r *replayReader) Close() error { return nil }

func (r *replayReader) Next(ctx context.Context) (transcode.RawFrame, error) {
	for {
		if r.off == r.tap.written {
			if !sleepCtx(ctx, 40*time.Millisecond) {
				return transcode.RawFrame{}, ctx.Err()
			}
			r.body.Reset(r.gen.next())
			if err := r.tap.fillTS(r.body); err != io.EOF {
				return transcode.RawFrame{}, err
			}
			continue
		}
		var b [tsPacket]byte
		n, next, err := r.tap.readAs(ctx, r.rd, r.off, b[:])
		if err != nil {
			return transcode.RawFrame{}, err
		}
		if n != tsPacket {
			return transcode.RawFrame{}, io.ErrUnexpectedEOF
		}
		r.off = next
		if b[1]&0x40 == 0 || int(b[1]&31)<<8|int(b[2]) != r.gen.video() {
			continue
		}
		pts, _ := pesTimes(b[:], payloadAt(b[:]))
		if pts > 0 {
			return transcode.RawFrame{SourcePTS: tsTime(readTS(b[pts:])), SourcePTSValid: true}, nil
		}
	}
}

func TestRejoiningTransportSkipsAiredPictures(t *testing.T) {
	for _, back := range []time.Duration{3 * time.Second, 30 * time.Second, 41 * time.Second} {
		t.Run(back.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				grant := &inputGrant{}
				rd := &tapReader{g: grant, paired: &pairedReader{}}
				body := new(bytes.Reader)
				tap := &upstreamTap{ctx: ctx, cancel: cancel, ts: newTSSplicer(), body: io.NopCloser(body), refs: map[*inputGrant]struct{}{grant: {}}, active: map[*tapReader]struct{}{rd: {}}}
				tap.cond = sync.NewCond(&tap.mu)
				tap.allocRingLocked(1 << 20)
				const floor = time.Minute
				src := &replayReader{body: body, tap: tap, rd: rd, gen: &tsGen{cc: map[int]byte{}, dts: int64((floor-back)/time.Second)*tsClockHz - 3600, gop: 25}}
				health := func() UpstreamHealth {
					tap.mu.Lock()
					tap.publishLocked()
					tap.mu.Unlock()
					h, _ := grant.snapHealth()
					return h
				}
				p := &providerBroadcastPlanner{s: &Service{}, lastAired: map[string]time.Duration{"primary": floor}}
				d := &providerBroadcastDecoder{decoder: src, planner: p, sourceID: "primary", ready: func() {}, frame: 40 * time.Millisecond, started: time.Now(), firstFrame: steadyReplayLimit, inputHealth: health}
				f, err := d.Next(ctx)
				h := health()
				t.Logf("wait %v, frame %v, edge %v", time.Since(d.started), f.SourcePTS, tsTime(h.EdgePTS))
				if err != nil || !h.Connected || h.EdgePTS < 0 || rd.paired.pictures.Load() == 0 {
					t.Fatalf("reader %v, health %+v", err, h)
				}
				if back <= steadyReplayLimit && f.SourcePTS != floor+d.frame {
					t.Fatalf("replayed or skipped pictures at %v", f.SourcePTS)
				}
				if back > steadyReplayLimit && (time.Since(d.started) > time.Second || f.SourcePTS < floor-back+steadyStarvedAfter) {
					t.Fatalf("clock restart at %v", f.SourcePTS)
				}
			})
		})
	}
}

// Reconnect at 25 fps. A replay runs at the same speed as a fresh clock.
// Exercise both first-picture budgets, including the second opening if
// a source starts its own clock at the same point on every connection.
func TestReturningTransportClock(t *testing.T) {
	const step = 40 * time.Millisecond
	for _, budget := range []time.Duration{steadyFirstFrameRejoin, steadyFirstFrameAlone} {
		for _, back := range []time.Duration{3 * time.Second, 10 * time.Second, 30 * time.Second, 39 * time.Second, 41 * time.Second, 2 * time.Hour, tsTime(tsWrap) - step} {
			t.Run(budget.String()+"/"+back.String(), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					floor := max(time.Minute, back)
					s := &Service{ctx: t.Context(), o: Options{Now: time.Now}}
					s.history.s = s
					one := StreamSource{ID: "primary", URL: "http://provider.test/one.ts", Enabled: true}
					p := &providerBroadcastPlanner{s: s, channel: Channel{ID: "c", StreamSources: []StreamSource{one}}, firstAired: true, ladder: newSteadyLadder(), lastAired: map[string]time.Duration{one.ID: floor}}
					start := time.Now()
					for opening := 1; opening <= 2; opening++ {
						src := &pacedDecoder{at: floor - back, last: floor + time.Minute, step: step}
						d := &providerBroadcastDecoder{decoder: src, planner: p, sourceID: one.ID, ready: func() {}, frame: step, started: time.Now(), firstFrame: budget, inputHealth: func() UpstreamHealth {
							return UpstreamHealth{Kind: "ts", LiveSocket: true, Connected: true, EdgePTS: int64(src.at) * tsClockHz / int64(time.Second)}
						}}
						f, err := d.Next(t.Context())
						if err == errSteadyFirstFrame && opening == 1 {
							if back < budget || back > steadyReplayLimit {
								t.Fatalf("unexpected second opening for %v", back)
							}
							p.attempt = &steadyAttempt{src: one, link: &steadyLink{ss: &session{}}, decoder: d}
							p.failed(err)
							continue
						}
						if err != nil {
							t.Fatal(err)
						}
						t.Logf("picture after %v of input on opening %d at %v", time.Since(start), opening, f.SourcePTS)
						if opening == 1 && back <= steadyReplayLimit && f.SourcePTS != floor+step {
							t.Fatalf("replay at %v", f.SourcePTS)
						}
						if back > steadyReplayLimit && back < steadyClockReset && time.Since(start) != steadyStarvedAfter+step {
							t.Fatal("lost the returning live clock")
						}
						if back >= steadyClockReset && time.Since(start) != step {
							t.Fatal("held the first picture")
						}
						d.Aired(f)
						return
					}
				})
			})
		}
	}
}

func TestBurstCannotEstablishALiveClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const step = 40 * time.Millisecond
		p := &providerBroadcastPlanner{s: &Service{}, lastAired: map[string]time.Duration{"primary": time.Minute}}
		src := &pacedDecoder{last: 2 * time.Minute, step: step, burst: 50}
		d := &providerBroadcastDecoder{decoder: src, planner: p, sourceID: "primary", ready: func() {}, frame: step, started: time.Now(), firstFrame: steadyFirstFrameRejoin, inputHealth: func() UpstreamHealth {
			return UpstreamHealth{Kind: "ts", LiveSocket: true, Connected: true, EdgePTS: int64(src.at) * tsClockHz / int64(time.Second)}
		}}
		f, err := d.Next(t.Context())
		if err != nil || time.Since(d.started) < steadyStarvedAfter || f.SourcePTS < 49*step+steadyStarvedAfter {
			t.Fatalf("burst trusted at %v after %v: %v", f.SourcePTS, time.Since(d.started), err)
		}
	})
}
