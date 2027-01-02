package livetv

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// Count RoundTrips, including retries below the tap. Each viewer tries to
// acquire the channel again once a second for as long as it is unavailable.
func TestFailedChannelOpeningCount(t *testing.T) {
	for _, refused := range []bool{false, true} {
		for _, limit := range []int{0, 1} {
			var single [2]int
			for _, readers := range []int{1, 2, 5, 10} {
				t.Run(fmt.Sprintf("refused%t/limit%d/readers%d", refused, limit, readers), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
						defer cancel()
						const raw = "http://provider/channel"
						start := time.Now()
						var mu sync.Mutex
						var counts [2]int
						var last time.Time
						s := Service{ctx: ctx, o: Options{HTTPClient: &http.Client{Transport: lifecycleTransport(func(req *http.Request) (*http.Response, error) {
							mu.Lock()
							elapsed := time.Since(start)
							if elapsed < time.Minute {
								counts[0]++
							}
							if elapsed < 10*time.Minute {
								counts[1]++
							}
							gap := openingGap
							if counts[1] > openingBurst && elapsed < 10*time.Minute {
								gap = openingRest
							}
							if !last.IsZero() && time.Since(last) < gap {
								t.Errorf("opens only %s apart", time.Since(last))
							}
							last = time.Now()
							mu.Unlock()
							if refused {
								return &http.Response{Request: req, StatusCode: 403, Body: io.NopCloser(strings.NewReader(""))}, nil
							}
							<-req.Context().Done()
							return nil, req.Context().Err()
						})}}}
						r := &s.inputRelay.taps
						grant := func() *inputGrant {
							return &inputGrant{ctx: ctx, histChannel: "channel", histSrc: StreamSource{ID: "input"}}
						}
						anchor := grant()
						old, _, err := r.acquire(raw, "provider", limit, anchor)
						if err != nil {
							t.Fatal(err)
						}
						old.ctx, old.cancel = context.WithCancel(ctx)
						old.ts = newTSSplicer()
						old.ts.clock = 20 * tsClockHz
						close(old.ready)
						go func() {
							_, err := s.reconnectTap(old, raw, io.EOF, tapStallDecision{})
							old.close(err)
						}()
						time.Sleep(250 * time.Millisecond) // keep arrivals off the timeout boundary
						var wg sync.WaitGroup
						for ctx.Err() == nil {
							for range readers {
								wg.Go(func() {
									g := grant()
									tap, created, err := r.acquire(raw, "provider", limit, g)
									if err == nil {
										if created {
											s.openTap(tap, g, raw, http.Header{}, ctx)
										}
										<-tap.ready
										r.release(g)
									}
								})
							}
							if !sleepCtx(ctx, time.Second) {
								break
							}
						}
						wg.Wait()
						r.release(anchor)
						synctest.Wait()
						t.Logf("60s/600s %v", counts)
						if refused && (counts[0] > 8 || counts[1] > 44) || !refused && (counts[0] > 6 || counts[1] > 25) {
							t.Errorf("more than beta.1: %v", counts)
						}
						// More viewers never open more, save the one opening that falls on the edge of the ten minutes.
						if readers == 1 {
							single = counts
						} else if single[1] != 0 && (counts[0] > single[0] || counts[1] > single[1]+1) {
							t.Errorf("got %v with %d readers vs %v alone", counts, readers, single)
						}
					})
				})
			}
		}
	}
}

// A successful HTTP response is not proof of four seconds of programme.
// The recording should get the same retry budget with or without viewers.
func TestRecordingSurvivesShortReconnects(t *testing.T) {
	var alone time.Duration
	for _, joining := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			opens := 0
			s := Service{ctx: ctx, o: Options{HTTPClient: &http.Client{Transport: lifecycleTransport(func(req *http.Request) (*http.Response, error) {
				opens++
				return &http.Response{StatusCode: 200, Request: req, Body: io.NopCloser(strings.NewReader(string(makeValidTSPacket())))}, nil
			})}}}
			r := &s.inputRelay.taps
			rec := &inputGrant{ctx: ctx}
			tap, _, err := r.acquire("same", "account", 1, rec)
			if err != nil {
				t.Fatal(err)
			}
			tap.ctx, tap.cancel = context.WithCancel(ctx)
			tap.ts = newTSSplicer()
			tap.ring = make([]byte, 64*tsPacket)
			close(tap.ready)
			start := time.Now()
			go s.pumpTap(tap, "http://provider/channel", strings.NewReader(""))
			if joining {
				go func() {
					for sleepCtx(ctx, time.Second) {
						go func() {
							g := &inputGrant{ctx: ctx}
							_, _, _ = r.acquire("same", "account", 1, g)
							r.release(g)
						}()
					}
				}()
			}
			<-tap.closedDone
			elapsed := time.Since(start)
			cancel()
			synctest.Wait()
			t.Logf("joins=%v, EOF after %v, failures=%d opens=%d", joining, elapsed, tap.failures, opens)
			if tap.failures != tapGiveUpAfter || opens != tapGiveUpAfter-1 {
				t.Fatal("wrong attempt count")
			}
			if !joining {
				alone = elapsed
			} else if elapsed != alone {
				t.Fatalf("recording ended at %s, alone %s", elapsed, alone)
			}
		})
	}
}
