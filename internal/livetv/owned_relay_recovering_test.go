package livetv

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
)

// Keep both slots occupied. A is recovering, B has a recording or a
// paused viewer. The newcomer to A must never request a third slot.
func TestRecoveringInputIsNotALineLimit(t *testing.T) {
	for _, mode := range []string{"recording", "paused", "backup", "leave", "2s", "5s", "10s"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				bus, rec := events.NewTestBus(t)
				s := Service{ctx: t.Context(), o: Options{Events: bus}}
				r := &s.inputRelay.taps
				const raw = "http://provider/a"
				login := &loginLease{login: "x", limit: 2}
				grant := func() *inputGrant {
					return &inputGrant{ctx: t.Context(), login: login, source: "provider", resources: map[string]*relayResource{"0": {url: raw}}}
				}
				a, b, g := grant(), grant(), grant()
				g.firstStart.Store(mode != "backup") // no indexed pictures in this failed input
				source, limit := s.tapSource(t.Context(), g)
				key := g.rootTapKey(raw, nil, nil)
				first, _, _ := r.acquire(key, source, limit, a)
				defer r.release(a)
				other, _, _ := r.acquire("B", source, limit, b)
				defer r.release(b)
				if mode == "recording" {
					other.readers = 1
				}
				first.failed = true
				first.reopening = make(chan struct{})
				first.ts = newTSSplicer()
				first.status = 200
				close(first.ready)
				ss := &session{info: SessionInfo{Channel: Channel{StreamSources: []StreamSource{{URL: raw}}}}}
				s.inputRelay.bySess = map[*session]*inputGrant{ss: g}
				defer r.release(g)
				start := time.Now()
				resume := func() {
					first.mu.Lock()
					first.failed = false
					first.writeLocked(makeValidTSPacket())
					close(first.reopening)
					first.reopening = nil
					first.mu.Unlock()
				}
				after, _ := time.ParseDuration(mode)
				if after > 0 {
					time.AfterFunc(after, resume)
				}
				ctx, cancel := context.WithTimeout(t.Context(), iptvStartMax)
				defer cancel()
				if mode == "leave" {
					time.AfterFunc(100*time.Millisecond, cancel)
				}
				if mode == "backup" {
					ss.info.Channel.StreamSources = append(ss.info.Channel.StreamSources, StreamSource{URL: "http://another/input"})
				}
				head, _, err := s.sniffInput(ctx, ss, 7)
				elapsed := time.Since(start)
				switch {
				case mode == "leave":
					if !errors.Is(err, context.Canceled) || elapsed != 100*time.Millisecond {
						t.Errorf("left after %v: %v", elapsed, err)
					}
				case after > 0:
					if err != nil || len(head) != 7 || elapsed != after {
						t.Errorf("picture at %v after return at %v: %v", elapsed, after, err)
					}
				default:
					if errors.Is(err, ErrProviderBusy) || errors.Is(err, core.ErrStreamLimit) || Diagnose("source_start", err).Code != "source_unavailable" {
						t.Errorf("wrong failure at %v: %v", elapsed, err)
					}
					if mode == "backup" {
						alt := grant()
						alt.source = "backup"
						alt.resources["0"].url = "http://another/input"
						src, n := s.tapSource(t.Context(), alt)
						next, _, e := r.acquire(alt.rootTapKey(alt.rootURL(), nil, nil), src, n, alt)
						if e != nil {
							t.Fatal(e)
						}
						defer r.release(alt)
						gen := &tsGen{cc: map[int]byte{}, gop: 25, dts: 900000}
						next.ts = newTSSplicer()
						next.status = 200
						next.ring = make([]byte, 1000*tsPacket)
						next.writeLocked(gen.psi())
						for range 26 {
							next.writeLocked(gen.next())
						}
						close(next.ready)
						s.inputRelay.bySess[ss] = alt
						if prefix, _, e := s.sniffInput(ctx, ss, 7); e != nil || len(prefix) != 7 || prefix[0] != 0x47 {
							t.Fatalf("backup: %v", e)
						}
						s.inputRelay.bySess[ss] = g
					}
					if mode == "backup" && elapsed > retiringTapWait {
						t.Errorf("backup delayed %s", elapsed)
					}
					resume()
					if head, _, err := s.sniffInput(t.Context(), ss, 7); err != nil || len(head) != 7 {
						t.Errorf("second press: %v", err)
					}
				}
				synctest.Wait()
				if other.closed || r.open(source) != 2 || len(rec.OfType(events.EventLiveTVProviderLimitReached)) != 0 {
					t.Error("lost other input or reported full account")
				}
			})
		})
	}
}
