package vela

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

// simLine is the line to the player behind a socket buffer or a proxy. A write
// returns when what is left to send fits in there.
type simLine struct {
	bps, buffer float64 // bits
	empty       time.Time
}

func (l *simLine) write(bytes int) {
	now := time.Now()
	if l.empty.Before(now) {
		l.empty = now
	}
	l.empty = l.empty.Add(simTime(float64(bytes) * 8 / l.bps))
	time.Sleep(time.Until(l.empty) - simTime(l.buffer/l.bps))
}

func simTime(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

type simWriter struct {
	header http.Header
	line   *simLine // nil takes nothing until the end
	end    <-chan struct{}
	fails  func() // after the first megabyte
	bytes  int
}

func (w *simWriter) Header() http.Header { return w.header }
func (w *simWriter) WriteHeader(int)     {}
func (w *simWriter) Flush()              { time.Sleep(time.Until(w.line.empty)) }
func (w *simWriter) Write(p []byte) (int, error) {
	if w.bytes += len(p); w.fails != nil && w.bytes > 1e6 {
		w.fails()
		return 0, errors.New("the player has gone")
	}
	if w.line == nil {
		<-w.end
		return 0, errors.New("the player has gone")
	}
	w.line.write(len(p))
	return len(p), nil
}

// A pause has two possible reasons: the line to the player, or the source of the file.
// Only the line is a reason to give the original up at once. Where the source keeps up
// with the film, everything is as it was before Ether looked at the source.
func TestSlowSourceIsNotASlowLine(t *testing.T) {
	const M, MiB = 1e6, 8 << 20 // bits
	type speed struct{ at, bps float64 }
	type report struct {
		at     float64
		state  string
		player float64 // what it measures from then on
	}
	onePause := []report{{0, "playing", 0}, {11, "buffering", 0}}
	measured := []report{{0, "playing", 5 * M}, {11, "buffering", 5 * M}}
	const never = 0
	const offBeat = 137 * time.Microsecond // nothing ends at the very moment of a report
	for _, tc := range []struct {
		name    string
		film    float64 // 55.5 Mbit/s
		source  []speed
		line    float64
		buffer  float64 // bits that the line holds
		ranges  float64 // bits that the player asks for at a time, 0 for the rest of the film
		rest    float64 // seconds until it asks for more
		piece   int     // bytes that Ether reads at a time, 64 KiB; of a megabyte half first
		flush   bool    // after each piece
		fails   string  // how a write ends after a megabyte; the player asks again
		reports []report
		every   float64 // seconds between the reports in between, 1
		later   float64 // seconds the film has played well before all this
		asked   float64 // seconds that the first read waits for the source before Ether holds it
		held    float64 // seconds until Ether lets the first read go to the source
		aside   int     // bytes that another request waits for from 8 to 14 seconds
		old     string  // a response from before a jump still "waits" or "writes"
		fixed   bool    // the app does not adapt itself
		down    float64 // when the original is given up
		budget  float64 // for the next quality then
		lowest  bool    // which is the lowest if nothing fits
	}{
		// What was reported.
		{name: "slow source", source: []speed{{0, 5.4 * M}}, line: 1000 * M, reports: onePause, down: 26, budget: 44.4 * M, lowest: true},
		{name: "slow source after an hour", source: []speed{{0, 5.4 * M}}, line: 1000 * M, later: 3600, reports: onePause, down: 26, budget: 44.4 * M, lowest: true},
		{name: "slow source, as the player measures it", source: []speed{{0, 5.4 * M}}, line: 1000 * M, reports: measured, down: 26, budget: 44.4 * M, lowest: true},
		{name: "slow source, fixed quality", source: []speed{{0, 5.4 * M}}, line: 1000 * M, reports: measured, fixed: true, down: 26, budget: 44.4 * M, lowest: true},
		{name: "slow source in large pieces", source: []speed{{0, 5.4 * M}}, line: 1000 * M, piece: 4 << 20, reports: measured, down: 26, budget: 44.4 * M, lowest: true},
		{name: "slow source, short ranges", source: []speed{{0, 5.4 * M}}, line: 1000 * M, ranges: MiB / 8, rest: 0.02, reports: measured, down: 26, budget: 44.4 * M, lowest: true},
		{name: "slow source, an app that reports every five seconds", source: []speed{{0, 5.4 * M}}, line: 1000 * M, every: 5, reports: measured, down: 30, budget: 44.4 * M, lowest: true},
		// The source turns slow before a pause.
		{name: "slow after the first filling", source: []speed{{0, 91 * M}, {7, 5 * M}}, line: 1000 * M, reports: []report{{0, "buffering", 0}, {2, "playing", 0}, {11.4, "buffering", 5 * M}}, down: 27, budget: 44.4 * M, lowest: true},
		{name: "slow after the first filling, every five seconds", source: []speed{{0, 91 * M}, {7, 5 * M}}, line: 1000 * M, every: 5, reports: []report{{0, "buffering", 0}, {2, "playing", 0}, {11.4, "buffering", 5 * M}}, down: 30, budget: 44.4 * M, lowest: true},
		{name: "slow after the first filling, fixed quality", source: []speed{{0, 91 * M}, {7, 5 * M}}, line: 1000 * M, reports: []report{{0, "buffering", 0}, {2, "playing", 0}, {11.4, "buffering", 5 * M}}, fixed: true, down: 27, budget: 44.4 * M, lowest: true},
		{name: "stuck after the first filling", source: []speed{{0, 91 * M}, {7, 0}}, line: 1000 * M, reports: []report{{0, "buffering", 0}, {2, "playing", 0}, {11.4, "buffering", 5 * M}}, down: 27, budget: 44.4 * M, lowest: true},
		{name: "slow before a second pause", source: []speed{{0, 91 * M}, {20, 5 * M}, {36, 91 * M}}, line: 1000 * M, reports: []report{{0, "playing", 0}, {8, "buffering", 0}, {10, "playing", 0}, {24, "buffering", 5 * M}, {37, "playing", 0}}, down: never},
		{name: "slow before a pause much later", source: []speed{{0, 131 * M}, {46, 5.3 * M}, {58, 131 * M}}, line: 524 * M, ranges: MiB / 8, reports: []report{{0, "buffering", 0}, {1, "playing", 0}, {50, "buffering", 5.24 * M}, {59, "playing", 0}}, down: never},
		{name: "stuck before the third pause, fixed quality", source: []speed{{0, 91 * M}, {34, 0}}, line: 1000 * M, reports: []report{{0, "playing", 0}, {8, "buffering", 0.4 * M}, {9, "playing", 0.4 * M}, {15, "buffering", 0.4 * M}, {16, "playing", 0.4 * M}, {44, "buffering", 0.4 * M}}, fixed: true, down: 44, budget: 44.4 * M, lowest: true},
		{name: "slow, then nothing at all", source: []speed{{0, 5.3 * M}, {5, 0}}, line: 524 * M, ranges: MiB / 8, reports: []report{{0, "buffering", 0}}, down: 15, budget: 44.4 * M, lowest: true},
		{name: "slow, then nothing at all, fixed quality", source: []speed{{0, 5.3 * M}, {5, 0}}, line: 524 * M, ranges: MiB / 8, reports: []report{{0, "buffering", 0}}, fixed: true, down: 15, budget: 44.4 * M, lowest: true},
		{name: "small film, the source stops", film: 1.5 * M, source: []speed{{0, 6 * M}, {10, 0}}, line: 100 * M, piece: 1 << 20, reports: []report{{0, "playing", 0}, {14, "buffering", 0.5 * M}}, down: 29, budget: 1.2 * M, lowest: true},
		{name: "slow after Ether's own wait", source: []speed{{0, 5.4 * M}}, line: 1000 * M, held: 5.5, reports: []report{{0, "buffering", 5 * M}}, down: 21, budget: 44.4 * M, lowest: true},
		// Writes that fail don't keep the line busy for good.
		{name: "slow source, writes fail", source: []speed{{0, 5.4 * M}}, line: 1000 * M, fails: "error", reports: measured, down: 26, budget: 44.4 * M, lowest: true},
		{name: "slow source, writes panic", source: []speed{{0, 5.4 * M}}, line: 1000 * M, fails: "panic", reports: measured, down: 26, budget: 44.4 * M, lowest: true},

		// The source comes back during the pause.
		{name: "slow for a moment", source: []speed{{0, 100 * M}, {10, 5 * M}, {12.5, 1000 * M}}, line: 100 * M, reports: []report{{0, "playing", 0}, {10, "buffering", 0}}, down: never},
		{name: "slow for a moment, fixed quality", source: []speed{{0, 100 * M}, {10, 5 * M}, {12.5, 1000 * M}}, line: 100 * M, reports: []report{{0, "playing", 0}, {10, "buffering", 0}}, fixed: true, down: never},

		// The source keeps up. All of these are what Ether did before.
		{name: "after Ether's own wait", source: []speed{{0, 100 * M}}, line: 1000 * M, held: 5.5, reports: []report{{0, "buffering", 0}}, down: never},
		{name: "after Ether's own wait, fixed quality", source: []speed{{0, 100 * M}}, line: 1000 * M, held: 5.5, reports: []report{{0, "buffering", 0}}, fixed: true, down: never},
		{name: "Ether's own wait after one for the source", source: []speed{{0, 100 * M}}, line: 1000 * M, asked: 1.6, held: 2.6, every: 5, reports: []report{{0, "buffering", 20 * M}}, down: 5, budget: 16 * M},
		{name: "Ether's own wait after one for the source, fixed quality", source: []speed{{0, 100 * M}}, line: 1000 * M, asked: 1.6, held: 2.6, every: 5, reports: []report{{0, "buffering", 20 * M}}, fixed: true, down: 5, budget: 16 * M},
		{name: "small film, slow line, socket buffer", film: 3.8 * M, source: []speed{{0, 4 * M}}, line: 2.2 * M, buffer: 2 * MiB, piece: 1 << 20, reports: []report{{0, "playing", 0}, {6, "buffering", 0}}, down: 22, budget: 2.51 * M},
		{name: "small film, proxy", film: 3.8 * M, source: []speed{{0, 4 * M}}, line: 100 * M, piece: 1 << 20, reports: []report{{0, "buffering", 2.7 * M}, {5, "playing", 2.7 * M}, {12, "buffering", 2.7 * M}}, down: 12, budget: 2.16 * M},
		{name: "small film, proxy, fixed quality", film: 3.8 * M, source: []speed{{0, 4 * M}}, line: 100 * M, piece: 1 << 20, reports: []report{{0, "playing", 0}, {6, "buffering", 1.6 * M}, {8, "playing", 1.6 * M}, {12, "buffering", 1.6 * M}, {14, "playing", 1.6 * M}, {20, "buffering", 1.6 * M}}, fixed: true, down: 20, budget: 1.28 * M, lowest: true},
		{name: "smaller film, slow line, socket buffer", film: 1.5 * M, source: []speed{{0, 2 * M}}, line: 0.9 * M, buffer: 2 * MiB, piece: 1 << 20, reports: []report{{0, "buffering", 0}}, down: never},
		{name: "small film, slow line", film: 3 * M, source: []speed{{0, 3.5 * M}}, line: 1.5 * M, buffer: MiB / 2, piece: 1 << 20, reports: []report{{0, "buffering", 1.4 * M}}, down: 4, budget: 1.12 * M},
		{name: "a small read waits beside the film", source: []speed{{0, 100 * M}}, line: 20 * M, buffer: 2 * MiB, ranges: 2 * MiB, aside: 8 << 10, reports: []report{{0, "buffering", 0}, {2, "playing", 0}, {11, "buffering", 0}, {16, "playing", 0}}, down: 11, budget: 16.95 * M},
		{name: "a read of 64 KiB waits beside the film", source: []speed{{0, 100 * M}}, line: 20 * M, buffer: 2 * MiB, ranges: 2 * MiB, aside: 64 << 10, reports: []report{{0, "buffering", 0}, {2, "playing", 0}, {11, "buffering", 0}, {16, "playing", 0}}, down: 11, budget: 16.95 * M},
		{name: "slow line", source: []speed{{0, 1000 * M}}, line: 20 * M, reports: onePause, down: 16, budget: 18.86 * M},
		{name: "slow line after an hour", source: []speed{{0, 1000 * M}}, line: 20 * M, later: 3600, reports: onePause, down: 16, budget: 18.86 * M},
		{name: "slow line, as the player measures it", source: []speed{{0, 1000 * M}}, line: 20 * M, reports: []report{{0, "playing", 19 * M}, {11, "buffering", 19 * M}}, down: 15, budget: 15.2 * M},
		{name: "slow line, socket buffer", source: []speed{{0, 60 * M}}, line: 20 * M, buffer: 2 * MiB, reports: onePause, down: 16, budget: 18.83 * M},
		{name: "line a little too slow", source: []speed{{0, 1000 * M}}, line: 45 * M, reports: onePause, down: 27, budget: 38.34 * M},
		{name: "line a little too slow, two pauses", source: []speed{{0, 1000 * M}}, line: 45 * M, reports: []report{{0, "playing", 0}, {5, "buffering", 0}, {13, "playing", 0}, {21, "buffering", 0}}, down: 21, budget: 38.37 * M},
		{name: "slow line, fixed quality", source: []speed{{0, 1000 * M}}, line: 20 * M, reports: onePause, fixed: true, down: 16, budget: 18.86 * M},
		{name: "slow line, writes flushed", source: []speed{{0, 1000 * M}}, line: 20 * M, buffer: 2 * MiB, ranges: 2 * MiB, flush: true, reports: onePause, down: 16, budget: 16.36 * M},
		{name: "slow line, short ranges", source: []speed{{0, 87.4 * M}}, line: 37.4 * M, ranges: MiB / 16, reports: onePause, down: 16, budget: 21 * M},
		{name: "small film on a slow line, short ranges", film: 12 * M, source: []speed{{0, 26.2 * M}}, line: 6.55 * M, ranges: MiB / 16, reports: onePause, down: 16, budget: 4.27 * M},
		{name: "proxy, short ranges", source: []speed{{0, 87.4 * M}}, line: 524 * M, ranges: MiB / 16, rest: 0.013, reports: []report{{0, "playing", 26.2 * M}, {11, "buffering", 26.2 * M}}, down: 15, budget: 20.96 * M},
		{name: "proxy takes it faster than it passes it on", source: []speed{{0, 200 * M}}, line: 1000 * M, reports: []report{{0, "playing", 45 * M}, {5, "buffering", 45 * M}, {13, "playing", 45 * M}, {21, "buffering", 45 * M}}, down: 21, budget: 36 * M},
		{name: "ranges into a socket buffer", source: []speed{{0, 60 * M}}, line: 35 * M, buffer: 2 * MiB, ranges: 2 * MiB, reports: onePause, down: 21, budget: 28.82 * M},
		{name: "ranges into a socket buffer, as the player measures it", source: []speed{{0, 60 * M}}, line: 35 * M, buffer: 2 * MiB, ranges: 2 * MiB, reports: []report{{0, "playing", 33 * M}, {5, "buffering", 33 * M}, {13, "playing", 33 * M}, {21, "buffering", 33 * M}}, down: 9, budget: 26.4 * M},
		{name: "ranges into a socket buffer, faster source", source: []speed{{0, 100 * M}}, line: 35 * M, buffer: 2 * MiB, ranges: 2 * MiB, reports: onePause, down: 20, budget: 28.76 * M},
		{name: "source just fast enough, a megabyte at a time", film: 12 * M, source: []speed{{0, 12.3 * M}}, line: 6 * M, buffer: 6 * MiB, piece: 1 << 20, reports: onePause, down: 16, budget: 5.14 * M},
		{name: "ranges into a small socket buffer", source: []speed{{0, 60 * M}}, line: 35 * M, buffer: 0.35 * MiB, ranges: 2 * MiB, reports: onePause, down: 19, budget: 28.7 * M},
		{name: "jump, an old response waits", source: []speed{{0, 1000 * M}}, line: 20 * M, old: "waits", reports: []report{{0, "playing", 20 * M}, {6, "buffering", 20 * M}, {7, "playing", 20 * M}, {8, "buffering", 20 * M}}, down: 8, budget: 16 * M},

		// A jump away from a response that the player no longer takes.
		{name: "jump, an old response writes", source: []speed{{0, 5.4 * M}}, line: 1000 * M, old: "writes", reports: []report{{0, "playing", 5 * M}, {6, "buffering", 5 * M}, {7, "playing", 5 * M}, {8, "buffering", 5 * M}, {20, "playing", 5 * M}}, down: never},

		// Both are slow, or the source is only a little too slow: as before, unless it is certain.
		{name: "both slow, the line more so", source: []speed{{0, 20 * M}}, line: 5 * M, reports: onePause, down: 16, budget: 4.41 * M},
		{name: "both slow, the source more so", source: []speed{{0, 5 * M}}, line: 20 * M, reports: onePause, down: 16, budget: 4.59 * M},
		{name: "both slow, the line more so, ranges into a socket buffer", source: []speed{{0, 50 * M}}, line: 35 * M, buffer: 2 * MiB, ranges: 2 * MiB, reports: onePause, down: 19, budget: 28.7 * M},
		{name: "both slow, a large socket buffer and hardly a gap", source: []speed{{0, 45 * M}}, line: 40 * M, buffer: 4 * MiB, ranges: 4 * MiB, reports: []report{{0, "playing", 30 * M}, {11, "buffering", 30 * M}}, down: 26, budget: 44.4 * M, lowest: true},
		{name: "source a little too slow", source: []speed{{0, 35 * M}}, line: 65 * M, reports: []report{{0, "playing", 35 * M}, {5, "buffering", 35 * M}, {13, "playing", 35 * M}, {21, "buffering", 35 * M}}, down: 9, budget: 28 * M},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				film := tc.film
				if film == 0 {
					film = 55.5 * M
				}
				piece := tc.piece
				if piece == 0 {
					piece = 64 << 10
				}
				data := make([]byte, piece)
				s := &playSession{canHandoff: true, source: 1, seek: 1, media: frontend.MediaInfo{BitrateKbps: int(film / 1000)}}
				s.client.Features.AdaptiveHLS = !tc.fixed
				ctx, cancel := context.WithCancel(t.Context())
				var responses sync.WaitGroup
				get := func(line *simLine, bytes int, body http.HandlerFunc) {
					i := &instance{sessions: map[string]*playSession{"session": s}, host: frontend.Host{Sessions: frontendtest.Sessions{ServeMediaFunc: body}}}
					w := &simWriter{header: http.Header{}, line: line, end: ctx.Done()}
					if tc.fails != "" {
						w.fails = func() {
							if tc.fails == "panic" {
								panic(http.ErrAbortHandler)
							}
						}
					}
					defer func() {
						if err := recover(); err != nil && err != http.ErrAbortHandler {
							panic(err)
						}
					}()
					req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/sessions/media/session/grant/file", nil)
					if bytes > 0 {
						req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", 1<<20, 1<<20+bytes-1))
					}
					i.serveObservedMedia(w, req)
				}
				if tc.old != "" {
					responses.Go(func() {
						get(nil, 0, func(w http.ResponseWriter, _ *http.Request) {
							if tc.old == "writes" {
								_, _ = w.Write(data)
							}
							<-ctx.Done()
						})
					})
					time.Sleep(10 * time.Second)
					s.mu.Lock()
					s.seek++
					s.mu.Unlock()
				}
				for pos := 0.0; pos < tc.later; pos++ {
					s.mu.Lock()
					s.observeDirectDelivery(time.Now(), "playing", simTime(pos), 0)
					s.position = simTime(pos)
					s.mu.Unlock()
					time.Sleep(time.Second)
				}
				began := time.Now()

				// The source reads a few pieces ahead while the player takes one.
				body := func(w http.ResponseWriter, r *http.Request) {
					time.Sleep(time.Until(began.Add(simTime(tc.asked))))
					if wait := time.Until(began.Add(simTime(tc.held))); wait > 0 {
						over := core.SourceWaits(r.Context())
						time.Sleep(wait)
						over()
					}
					left := int(tc.ranges / 8)
					if left == 0 {
						left = math.MaxInt
					}
					w.Header().Set("Content-Length", "1000000000")
					w.WriteHeader(http.StatusPartialContent)
					read := min(piece, 512<<10) // the first
					if piece != 1<<20 {
						read = piece
					}
					for ready := time.Now(); left > 0; left, read = left-read, piece {
						read = min(read, left)
						bps := 0.0
						for _, c := range tc.source {
							if !ready.Before(began.Add(simTime(c.at))) {
								bps = c.bps
							}
						}
						if bps == 0 {
							<-ctx.Done()
							return
						}
						took := simTime(float64(read) * 8 / bps)
						if early := time.Now().Add(-4 * took); ready.Before(early) {
							ready = early
						}
						ready = ready.Add(took)
						select {
						case <-ctx.Done():
							return
						case <-time.After(time.Until(ready)):
						}
						if _, err := core.WriteParts(data[:read], w.Write); err != nil {
							return
						}
						if tc.flush {
							w.(http.Flusher).Flush()
						}
					}
				}
				responses.Go(func() {
					line := &simLine{bps: tc.line, buffer: tc.buffer}
					time.Sleep(offBeat)
					for ctx.Err() == nil {
						get(line, int(tc.ranges/8), body)
						time.Sleep(time.Until(line.empty) + simTime(tc.rest))
					}
				})

				if tc.aside > 0 {
					responses.Go(func() {
						time.Sleep(8*time.Second + offBeat)
						get(&simLine{bps: tc.line}, tc.aside, func(w http.ResponseWriter, _ *http.Request) {
							time.Sleep(6 * time.Second)
							w.Header().Set("Content-Length", strconv.Itoa(tc.aside))
							w.WriteHeader(http.StatusPartialContent)
							_, _ = w.Write(make([]byte, tc.aside))
						})
					})
				}

				every := tc.every
				if every == 0 {
					every = 1
				}
				var down, budget float64
				var lowest bool
				var now report
				pos, next := s.position, 0
				last := tc.reports[len(tc.reports)-1].at
				for at := 0.0; at <= last+30 && down == 0; {
					if next < len(tc.reports) && tc.reports[next].at == at {
						now = tc.reports[next]
						next++
					}
					s.mu.Lock()
					s.observeDirectDelivery(time.Now(), now.state, pos, now.player)
					s.position = pos
					b, slow, anyway := s.weighLine(time.Now(), film)
					if slow && !s.directDelivery.buffering.IsZero() {
						down, budget, lowest = at, b, anyway
					}
					s.mu.Unlock()
					to := every * (math.Floor(at/every+1e-9) + 1)
					if next < len(tc.reports) {
						to = min(to, tc.reports[next].at)
					}
					if now.state == "playing" {
						pos += simTime(to - at)
					}
					time.Sleep(time.Until(began.Add(simTime(to))))
					at = to
				}
				if down != tc.down || math.Abs(budget-tc.budget) > 0.005*tc.budget || lowest != tc.lowest {
					t.Errorf("given up at %v s for %.2f Mbit/s (or the lowest: %v), want %v s (0 for never) for %.2f (%v)", down, budget/M, lowest, tc.down, tc.budget/M, tc.lowest)
				}
				cancel()
				responses.Wait()
			})
		})
	}
}
