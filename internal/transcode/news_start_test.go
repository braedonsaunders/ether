package transcode

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPaddedSegmentDuringNewsOutage(t *testing.T) {
	const back = 33 * time.Second // Play two seconds into the 35 s outage
	publication := defaultOptions().segmentTimeout
	for _, tc := range []struct {
		name                string
		away, leave, finish time.Duration
		picture             bool
	}{
		{"back", back, 0, back + time.Second, true},
		{"still away", time.Hour, 0, publication, false},
		{"encoder hung", 0, 0, segmentPadMax, false},
		{"viewer left", time.Hour, 25 * time.Second, 25 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lease := &flowLease{}
				lease.waiting.Store(tc.away > 0)
				hs := &Session{proto: core.ProtocolHLS, container: ContainerMPEGTS, dir: t.TempDir(), m: &Manager{opts: defaultOptions()}, log: slog.New(slog.DiscardHandler), segDur: 4 * time.Second, total: 900,
					sessionInput:    sessionInput{info: core.MediaInfo{Duration: time.Hour}},
					sessionEncoding: sessionEncoding{endSeg: -1, cur: &run{proc: &fakeProc{}, maxDone: -1, inputWait: lease, started: time.Now()}},
					sessionDelivery: sessionDelivery{done: []map[int]bool{{}}, changed: make(chan struct{})},
				}
				if tc.picture {
					if err := os.WriteFile(hs.trackSegPath(0, 0), []byte("segment 0"), 0600); err != nil {
						t.Fatal(err)
					}
					time.AfterFunc(tc.finish, func() {
						hs.mu.Lock()
						defer hs.mu.Unlock()
						hs.done[0][0] = true
						hs.cur.produced, hs.cur.maxDone = 1, 0
						hs.broadcastLocked()
					})
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.leave != 0 {
					time.AfterFunc(tc.leave, cancel)
				}
				if tc.away > 0 {
					time.AfterFunc(tc.away, func() { lease.waiting.Store(false) })
				}
				w := httptest.NewRecorder()
				r := httptest.NewRequestWithContext(ctx, "GET", "/segment.ts", nil)
				started := time.Now()
				aborted := false
				func() {
					defer func() {
						if e := recover(); e != nil {
							if e != http.ErrAbortHandler {
								panic(e)
							}
							aborted = true
						}
					}()
					hs.serveSegment(w, r, 0, 0)
				}()
				took := time.Since(started)
				if took < tc.finish || took > tc.finish+segmentPadEvery || aborted == tc.picture || !bytes.HasPrefix(w.Body.Bytes(), tsNullPacket) || bytes.Contains(w.Body.Bytes(), []byte("segment 0")) != tc.picture {
					t.Errorf("finished after %v, aborted %t, %d bytes, want picture %t at %v", took, aborted, w.Body.Len(), tc.picture, tc.finish)
				}
			})
		})
	}
}

func TestAdaptivePieceRetriedDuringNewsOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lease := &flowLease{}
		lease.waiting.Store(true)
		started := time.Now()
		original := &run{proc: &fakeProc{}, maxDone: -1, inputWait: lease, started: started}
		s := &Session{proto: core.ProtocolHLS, adaptiveHLS: true, container: ContainerMPEGTS, dir: t.TempDir(), m: &Manager{opts: defaultOptions()}, log: slog.New(slog.DiscardHandler), segDur: 4 * time.Second, total: 900,
			sessionAdaptation: sessionAdaptation{rungs: []rung{{id: "base"}, {id: "higher"}}},
			sessionInput:      sessionInput{info: core.MediaInfo{Duration: time.Hour}},
			sessionEncoding:   sessionEncoding{endSeg: -1, cur: original},
			sessionDelivery:   sessionDelivery{done: []map[int]bool{{}, {}}, changed: make(chan struct{})}}
		if err := os.WriteFile(s.trackSegPath(0, 0), []byte("piece zero"), 0600); err != nil {
			t.Fatal(err)
		}
		time.AfterFunc(34*time.Second, func() { lease.waiting.Store(false) })
		time.AfterFunc(35*time.Second, func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.cur == original && !original.stopped && !original.finished {
				s.done[0][0] = true
				original.produced, original.maxDone = 1, 0
				s.broadcastLocked()
			}
		})
		for attempt := 1; attempt <= 3; attempt++ {
			w := httptest.NewRecorder()
			r := httptest.NewRequestWithContext(t.Context(), "GET", "/segment.ts", nil)
			aborted := false
			func() {
				defer func() {
					if e := recover(); e != nil {
						if e != http.ErrAbortHandler {
							panic(e)
						}
						aborted = true
					}
				}()
				s.serveSegment(w, r, 0, 0)
			}()
			t.Logf("request %d at %v: status %d, aborted %t, bytes %d", attempt, time.Since(started), w.Code, aborted, w.Body.Len())
			if s.cur != original || original.stopped || original.finished {
				t.Fatal("lost the original run")
			}
			if !aborted && w.Code == http.StatusOK && bytes.HasSuffix(w.Body.Bytes(), []byte("piece zero")) {
				return
			}
		}
		t.Fatal("retries did not deliver the piece")
	})
}
