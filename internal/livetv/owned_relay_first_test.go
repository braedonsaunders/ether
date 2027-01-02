package livetv

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Simulate the sniff, probe, first copy and a restart on a single input.
// Only a new viewer may use the reserve. A second copy must never replay it.
func TestFirstViewerOnFailedInput(t *testing.T) {
	for _, away := range []int{10, 20, 60} {
		for _, press := range []int{5, 15} {
			t.Run(fmt.Sprintf("%ds/press%d", away, press), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var s Service
					const raw = "http://provider/channel"
					ss := &session{info: SessionInfo{Channel: Channel{StreamSources: []StreamSource{{URL: raw}}}}}
					g := &inputGrant{ctx: t.Context(), steady: true, reserve: 12 * time.Second, resources: map[string]*relayResource{"0": {url: raw}}}
					s.inputRelay.bySess = map[*session]*inputGrant{ss: g}
					g.firstStart.Store(true)
					old := &inputGrant{ctx: t.Context()}
					r := &s.inputRelay.taps
					key := g.rootTapKey(raw, nil, nil)
					tap, _, _ := r.acquire(key, "", 1, old)
					defer r.release(old)
					defer r.release(g)
					tap.status = 200
					tap.attach() // The first television is still watching.
					defer tap.detach()
					tap.ts = newTSSplicer()
					tap.ring = make([]byte, 2000*tsPacket)
					close(tap.ready)
					feed := func(b []byte) {
						out, marks := tap.ts.feed(b, nil, tap.written)
						tap.writeLocked(out)
						tap.indexLocked(marks)
					}
					gen := &tsGen{cc: map[int]byte{}, gop: 25, dts: 900000}
					for range 325 {
						feed(gen.next())
					}
					edge := tap.written
					tap.failed = true
					tap.freshFrom = edge
					tap.reopening = make(chan struct{})
					time.AfterFunc(time.Duration(away)*time.Second, func() {
						tap.mu.Lock()
						defer tap.mu.Unlock()
						tap.failed = false
						for range 50 {
							feed(gen.next())
						}
						close(tap.reopening)
						tap.reopening = nil
						tap.cond.Broadcast()
					})
					time.Sleep(time.Duration(press) * time.Second)
					ctx, cancel := context.WithTimeout(t.Context(), iptvProbeBudget)
					defer cancel()
					now := time.Now()
					head, _, err := s.sniffInput(ctx, ss, 7)
					if err != nil || len(head) != 7 || time.Since(now) > 0 {
						t.Fatalf("first press waited %v, %v", time.Since(now), err)
					}
					open := func() int64 {
						got, newTap, err := r.acquire(key, "", 1, g)
						if err != nil || newTap || got != tap {
							t.Fatalf("shared input: new=%t err=%v", newTap, err)
						}
						return tap.joinLocked(g, "")
					}
					probe := open()
					g.ownedRelay.Store(true)
					start := open()
					if press >= away {
						if start < edge {
							t.Fatal("recovered input replayed the outage")
						}
						return
					}
					if probe != start || start >= edge || tap.depthLocked(start) < 4*time.Second {
						t.Fatalf("no opening cuts: probe %d copy %d edge %d", probe, start, edge)
					}
					if _, _, _, _, err := r.tryAcquireOrManifest(key, "", 1, g, nil); err != errTapRecovering {
						t.Errorf("copy restart on old pictures: %v", err)
					}
					time.Sleep(time.Duration(away-press)*time.Second + time.Millisecond)
					if resume := open(); resume < edge || resume >= tap.written {
						t.Errorf("not fresh: %d want [%d,%d)", resume, edge, tap.written)
					}
				})
			})
		}
	}
}

func TestFailedReserveStartsInCurrentFormat(t *testing.T) {
	tap, feed := keyStartTap()
	gen := &tsGen{cc: map[int]byte{}, gop: 25, dts: 900000}
	for range 250 {
		feed(gen.next())
	}
	gen.ac3 = true
	gen.videoPID = 0x120
	for range 75 {
		feed(gen.next())
	}
	tap.failed = true
	tap.freshFrom = tap.written
	at, ok := tap.formatEntryLocked()
	if !ok || at == 0 || tap.depthLocked(at) > 4*time.Second {
		t.Fatal("missing format change")
	}
	g := &inputGrant{steady: true, reserve: 12 * time.Second}
	g.firstStart.Store(true)
	for _, mux := range []bool{false, true} {
		g.ownedRelay.Store(mux)
		if off := tap.joinLocked(g, ""); off < at || off >= tap.written {
			t.Errorf("mux=%t starts at %d, current format starts at %d", mux, off, at)
		}
	}
	if off := tap.joinLocked(g, ""); off != tap.written {
		t.Fatal("replayed on restart")
	}
}

func TestFirstStartCountsOnlyAvailableInputs(t *testing.T) {
	for _, backup := range []string{"disabled", "resting", "enabled"} {
		t.Run(backup, func(t *testing.T) {
			c := Channel{ID: "news", Kind: "iptv", Enabled: true, StreamSources: []StreamSource{
				{ID: "one", URL: "http://one.invalid/live", Enabled: true},
				{ID: "two", URL: "http://two.invalid/live", Enabled: backup != "disabled", Priority: 1},
			}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ss := &session{ctx: ctx, cancel: cancel, info: SessionInfo{ID: "viewer", Channel: c}}
			var s *Service
			seen := make(chan bool, 1)
			client := &http.Client{Transport: lifecycleTransport(func(r *http.Request) (*http.Response, error) {
				if g := s.sessionGrant(ss); g != nil {
					select {
					case seen <- g.firstStart.Load():
					default:
					}
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/vnd.apple.mpegurl"}}, Body: io.NopCloser(strings.NewReader("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nseg.ts\n")), Request: r}, nil
			})}
			s = testService(t, Options{HTTPClient: client})
			defer s.revokeInput(ss)
			if backup == "resting" {
				s.recordSourceHealth(c.ID, c.StreamSources[1], providerResponseError(503), false)
			}
			if err := s.startIPTV(t.Context(), ss, nil); err != nil {
				t.Fatal(err)
			}
			select {
			case first := <-seen:
				if first != (backup == "disabled") {
					t.Errorf("firstStart=%t with %s backup", first, backup)
				}
			default:
				t.Fatal("no opening grant")
			}
		})
	}
}
