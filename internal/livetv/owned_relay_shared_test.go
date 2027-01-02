package livetv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestTwoReadersReplaceFailedTap(t *testing.T) {
	for _, limit := range []int{0, 1} {
		t.Run(fmt.Sprintf("limit%d", limit), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var r tapRegistry
				var s Service
				grant := func() *inputGrant {
					return &inputGrant{ctx: t.Context(), steady: true, reserve: 12 * time.Second, lead: 4 * time.Second}
				}
				a, b := grant(), grant()
				old, _, err := r.acquire("channel", "provider", limit, a)
				if err != nil {
					t.Fatal(err)
				}
				if other, created, err := r.acquire("channel", "provider", limit, b); err != nil || created || other != old {
					t.Fatal("readers did not share the input")
				}
				old.ctx, old.cancel = context.WithCancel(t.Context())
				defer old.cancel()
				// One indexed packet per full picture, two seconds apart.
				feed := func(tap *upstreamTap, first, last int) {
					tap.mu.Lock()
					defer tap.mu.Unlock()
					tap.ts = newTSSplicer()
					for n := first; n <= last; n++ {
						off := int64(len(tap.ring))
						tap.ring = append(tap.ring, make([]byte, tsPacket)...)
						tap.ring[off] = byte(n)
						tap.ts.clock = int64(n-first) * 2 * tsClockHz
						tap.marks = append(tap.marks, tsMark{off: off, entry: off, key: true, clock: tap.ts.clock})
					}
					tap.written = int64(len(tap.ring))
					tap.ring = append(tap.ring, make([]byte, 2*tsPacket)...)
					tap.lastData = time.Now()
				}
				read := func(tap *upstreamTap, off int64, want int) int64 {
					var pkt [tsPacket]byte
					n, next, err := tap.read(t.Context(), off, pkt[:])
					if err != nil || n != len(pkt) || int(pkt[0]) != want {
						t.Fatalf("picture %d after %d, bytes=%d err=%v", pkt[0], want-1, n, err)
					}
					return next
				}
				feed(old, 1, 35)
				var left, right int64
				for n := 1; n <= 35; n++ {
					left = read(old, left, n)
					if n < 35 {
						right = read(old, right, n)
					}
				}
				if off := old.joinLocked(grant(), ""); off != 26*tsPacket {
					t.Fatalf("healthy join lost reserve: %d", off)
				}
				time.Sleep(20 * time.Second)
				// The last reconnect failed. The pump is waiting for its next attempt.
				old.failures = tapFailAfter
				var opens atomic.Int32
				var pkt [tsPacket]byte
				pkt[0] = 0x47
				s.o.HTTPClient = &http.Client{Transport: lifecycleTransport(func(req *http.Request) (*http.Response, error) {
					opens.Add(1)
					time.Sleep(100 * time.Millisecond)
					return &http.Response{StatusCode: 200, Request: req, Body: io.NopCloser(strings.NewReader(string(pkt[:])))}, nil
				})}
				recovered := make(chan error, 1)
				go func() {
					_, err := s.reconnectTap(old, "http://provider/channel", io.EOF, tapStallDecision{})
					if err != nil {
						old.close(err)
					}
					recovered <- err
				}()
				synctest.Wait()
				if !old.failed {
					t.Fatal("failure was not published")
				}
				if joined, err := r.canJoinOrOpen("channel", "provider", limit); joined || err != nil {
					t.Errorf("failed tap offered as live: %v %v", joined, err)
				}
				// The recording keeps its grant while the two new readers ask.
				start := time.Now()
				done := make(chan *upstreamTap, 2)
				newGrants := []*inputGrant{grant(), grant()}
				for _, g := range newGrants {
					go func() {
						tap, _, _ := r.acquire("channel", "provider", limit, g)
						done <- tap
					}()
				}
				synctest.Wait()
				if limit == 1 {
					if _, _, err := r.acquire("other", "provider", limit, grant()); !errors.Is(err, ErrProviderBusy) {
						t.Fatalf("recording lost its line: %v", err)
					}
				}
				if err := <-recovered; err != nil {
					t.Fatalf("recording interrupted: %v", err)
				}
				firstTap, secondTap := <-done, <-done
				if firstTap != old || secondTap != old || opens.Load() != 1 || time.Since(start) != 100*time.Millisecond || r.open("provider") != 1 {
					t.Fatalf("opens %d, waited %v", opens.Load(), time.Since(start))
				}
				read(old, right, 35)
				old.mu.Lock()
				for n := 36; n <= 37; n++ {
					old.marks = append(old.marks, tsMark{off: old.written, entry: old.written, key: true, clock: int64(n-1) * 2 * tsClockHz})
					pkt[0] = byte(n)
					old.writeLocked(pkt[:])
				}
				old.mu.Unlock()
				read(old, left, 36)
				for _, g := range newGrants {
					off := old.joinLocked(g, "")
					read(old, read(old, off, 36), 37)
					r.release(g)
				}
				r.release(a)
				r.release(b)
			})
		})
	}
}

// A recording and a viewer have exhausted the ring. The provider has
// accepted the next connection but has not sent its first packet yet.
func TestNewViewerWaitsForAcceptedReconnect(t *testing.T) {
	for _, limit := range []int{0, 1} {
		synctest.Test(t, func(t *testing.T) {
			var r tapRegistry
			viewer, recording := &inputGrant{ctx: t.Context()}, &inputGrant{ctx: t.Context()}
			old, _, err := r.acquire("channel", "provider", limit, viewer)
			if err != nil {
				t.Fatal(err)
			}
			if other, _, err := r.acquire("channel", "provider", limit, recording); err != nil || other != old {
				t.Fatal("not shared")
			}
			old.ctx, old.cancel = context.WithCancel(t.Context())
			defer old.cancel()
			old.ts = newTSSplicer()
			old.ring = make([]byte, 4*tsPacket)
			old.writeLocked(make([]byte, tsPacket))
			old.marks = []tsMark{{key: true}}
			old.failures = tapFailAfter - 1
			var calls atomic.Int32
			entered := make(chan struct{})
			rd, wr := io.Pipe()
			defer wr.Close()
			var countedUntil time.Time
			s := Service{o: Options{HTTPClient: &http.Client{Transport: lifecycleTransport(func(req *http.Request) (*http.Response, error) {
				if calls.Add(1) > 1 && limit == 1 && time.Now().Before(countedUntil) {
					return nil, errors.New("previous line still counted")
				}
				context.AfterFunc(req.Context(), func() { rd.Close() })
				close(entered)
				return &http.Response{StatusCode: 200, Body: rd, Request: req}, nil
			})}}}
			result := make(chan error, 1)
			go func() {
				body, err := s.reconnectTap(old, "http://provider/channel", io.EOF, tapStallDecision{})
				if err != nil {
					old.close(err)
					result <- err
					return
				}
				var pkt [tsPacket]byte
				_, err = io.ReadFull(body, pkt[:])
				old.mu.Lock()
				old.marks = append(old.marks, tsMark{off: old.written, entry: old.written, key: true, clock: tsClockHz})
				old.writeLocked(pkt[:])
				old.mu.Unlock()
				result <- err
			}()
			<-entered
			synctest.Wait()
			countedUntil = time.Now().Add(4 * time.Second)
			fresh := &inputGrant{ctx: t.Context(), reserve: 12 * time.Second}
			joined := make(chan *upstreamTap, 1)
			go func() {
				tap, _, _ := r.acquire("channel", "provider", limit, fresh)
				joined <- tap
			}()
			synctest.Wait()
			time.Sleep(100 * time.Millisecond)
			pkt := make([]byte, tsPacket)
			pkt[0] = 0x47
			if _, err := wr.Write(pkt); err != nil {
				t.Fatalf("limit %d: interrupted recording after HTTP 200: %v", limit, err)
			}
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			if got := <-joined; got != old || calls.Load() != 1 || time.Until(countedUntil) != 3900*time.Millisecond {
				t.Fatalf("limit %d: replaced=%t opens=%d", limit, got != old, calls.Load())
			}
			off := old.joinLocked(fresh, "")
			for _, at := range []int64{tsPacket, tsPacket, off} {
				var b [tsPacket]byte
				if _, _, err := old.read(t.Context(), at, b[:]); err != nil || b[0] != 0x47 {
					t.Fatalf("old picture at offset %d: %v", at, err)
				}
			}
			r.release(viewer)
			r.release(recording)
			r.release(fresh)
		})
	}
}
