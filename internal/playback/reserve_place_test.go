package playback

import (
	"context"
	"io"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	mib         = int64(1 << 20)
	mbps64      = 8_000_000        // bytes per second
	reserveTick = 10 * time.Second // between two reports
	reserveStep = 8 * mib          // one block of blockSource
)

// blockSource keeps what a reserve fetched. Like a debrid source, it skips
// stored blocks and everything before the client's newest Range.
type blockSource struct {
	*fakeSource
	mu       sync.Mutex
	stored   map[int64]bool
	calls    []prefetchCall
	delivery core.SourceDelivery
	rate     float64 // bytes per second from the network
	errs     []error // of the next requests, nil for a good one
	during   func()  // runs once, after the first block of a request
	again    int     // blocks a request met that were stored before
	running  int     // requests
	took     func(time.Duration)
}

func (s *blockSource) SourceDelivery() core.SourceDelivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.delivery
}

func (s *blockSource) PrefetchPlaybackRange(ctx context.Context, window *core.WarmReadWindow, at, n int64) (int64, int64, error) {
	s.mu.Lock()
	s.running++
	defer s.set(func(s *blockSource) { s.running-- })
	s.calls = append(s.calls, prefetchCall{Offset: at, Length: n})
	var err error
	if len(s.errs) > 0 {
		err, s.errs = s.errs[0], s.errs[1:]
	}
	during := s.during
	if err == nil {
		s.during = nil
	}
	busy := s.delivery.Busy
	s.mu.Unlock()
	if err != nil {
		return at, at, err
	}
	start, next, end := at, at, at+n
	for at < end && ctx.Err() == nil {
		if newest := window.Offset(); newest >= end {
			break
		} else if newest/reserveStep > at/reserveStep {
			at = newest
		}
		s.mu.Lock()
		if block := at / reserveStep; !s.stored[block] {
			s.stored[block] = true
			s.delivery.Bytes += reserveStep
			s.delivery.Fetches++
			s.delivery.Busy += time.Duration(float64(reserveStep) / s.rate * float64(time.Second))
		} else {
			s.again++
		}
		s.mu.Unlock()
		if during != nil {
			during()
			during = nil
		}
		if at > next {
			start = at
		}
		at = min((at/reserveStep+1)*reserveStep, end)
		next = at
	}
	s.mu.Lock()
	took := s.took
	busy = s.delivery.Busy - busy
	s.mu.Unlock()
	if took != nil {
		took(busy)
	}
	return start, next, ctx.Err()
}

func (s *blockSource) take() []prefetchCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	calls := s.calls
	s.calls = nil
	return calls
}

func (s *blockSource) set(edit func(*blockSource)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	edit(s)
}

type blockEngine struct{ *fakeEngine }

func (e *blockEngine) Open(ctx context.Context, id string, payload []byte) (core.MediaSource, error) {
	src, err := e.fakeEngine.Open(ctx, id, payload)
	if err != nil {
		return nil, err
	}
	return newBlockSource(src.(*fakeSource)), nil
}

func newBlockSource(src *fakeSource) *blockSource {
	return &blockSource{fakeSource: src, stored: map[int64]bool{}, rate: 5 * mbps64}
}

// reserveViewer plays an 64 Mbit/s film of two hours, so that a reserve of
// 256 MiB is 33 s of it.
type reserveViewer struct {
	*harness
	client string
	s      *session
	src    *blockSource
}

func newReserveRig(t *testing.T, opts ...harnessOpt) *harness {
	return newHarness(t, []*fakeRelease{mkv("A", mbps64*7200, 2*time.Hour)}, []string{"A"}, append([]harnessOpt{func(h *harness, _ *Options) {
		h.testEngine = &blockEngine{h.engine}
		h.resolver.candidates[0].Protocol = core.ProtocolTorrent
	}}, opts...)...)
}

func newReserveViewer(h *harness, client string) *reserveViewer {
	h.t.Helper()
	// The manager shares one open release between sessions. Here every
	// viewer has a film of its own.
	h.m.sharedMu.Lock()
	clear(h.m.shared)
	h.m.sharedMu.Unlock()
	s := h.m.lookup(prepareDirect(h, client).ID)
	src := s.current().src.(*blockSource)
	src.set(func(s *blockSource) { s.took = h.clock.Advance })
	return &reserveViewer{harness: h, client: client, s: s, src: src}
}

// open is a client Range at the bytes of a place in the film.
func (v *reserveViewer) open(at time.Duration) {
	_, readErr, writeErr := v.m.copyFrom(context.Background(), io.Discard, v.s.current(), offsetOf(at), 1, nil, false)
	if readErr != nil || writeErr != nil {
		v.t.Errorf("Range at %v: %v, %v", at, readErr, writeErr)
	}
}

func offsetOf(at time.Duration) int64 { return int64(at.Seconds() * mbps64) }

// say sends one report and returns what the reserve asked for. The next
// report comes a tick later.
func (v *reserveViewer) say(at time.Duration, state string) []prefetchCall {
	v.t.Helper()
	sent := v.clock.Now()
	v.report(at, state)
	for v.busy() {
		runtime.Gosched()
	}
	v.clock.Advance(sent.Add(reserveTick).Sub(v.clock.Now()))
	return v.src.take()
}

// report sends one and does not wait for the reserve.
func (v *reserveViewer) report(at time.Duration, state string) {
	v.s.recordMediaBytes(1, v.clock.Now())
	v.m.PlaybackProgress(owner.ID, v.client, movieKey, at, state)
}

func (v *reserveViewer) busy() (busy bool) {
	v.s.reserve.mu.Lock()
	busy = v.s.reserve.running
	v.s.reserve.mu.Unlock()
	v.m.mu.Lock()
	busy = busy || v.m.reserveActive > 0
	v.m.mu.Unlock()
	v.src.set(func(s *blockSource) { busy = busy || s.running > 0 })
	return busy
}

// play sends n reports of steady playback and returns the place after them.
func (v *reserveViewer) play(at time.Duration, n int) time.Duration {
	v.t.Helper()
	for range n {
		v.say(at, "playing")
		at += reserveTick
	}
	return at
}

// ahead is how much of the film is stored from a place on.
func (v *reserveViewer) ahead(at time.Duration) time.Duration {
	v.src.mu.Lock()
	defer v.src.mu.Unlock()
	from := offsetOf(at)
	block := from / reserveStep
	for v.src.stored[block] {
		block++
	}
	return time.Duration(float64(max(0, block*reserveStep-from)) / mbps64 * float64(time.Second))
}

// The reserve only counts on bytes it stored. A client that looks further on
// and comes back gets its reserve again at once.
func TestReserveAfterALookFurtherOn(t *testing.T) {
	const away = time.Hour
	for _, tc := range []struct {
		name string
		look func(v *reserveViewer, at time.Duration)
	}{
		{"during a request, not reported", func(v *reserveViewer, at time.Duration) {
			v.src.set(func(s *blockSource) { s.during = func() { v.open(away) } })
			v.play(at, 1)
		}},
		{"during a request, reported", func(v *reserveViewer, at time.Duration) {
			v.src.set(func(s *blockSource) { s.during = func() { v.open(away) } })
			v.play(at, 1)
			v.play(away, 2)
		}},
		{"before a request, not reported", func(v *reserveViewer, at time.Duration) {
			v.open(away)
			v.play(at, 1)
		}},
		{"before a request, reported", func(v *reserveViewer, at time.Duration) {
			v.open(away)
			v.play(at, 1)
			v.play(away, 2)
		}},
		{"during a request, into its middle", func(v *reserveViewer, at time.Duration) {
			v.src.set(func(s *blockSource) { s.during = func() { v.open(at + 30*time.Second) } })
			v.play(at, 1)
		}},
		{"during a repeated request, into its middle", func(v *reserveViewer, at time.Duration) {
			v.src.set(func(s *blockSource) {
				s.errs = []error{core.ErrNotAvailable}
				s.during = func() { v.open(at + 30*time.Second) }
			})
			v.play(at, 1)
		}},
		{"during a request, past its end and back", func(v *reserveViewer, at time.Duration) {
			v.src.set(func(s *blockSource) { s.during = func() { v.open(away); v.open(at + 30*time.Second) } })
			v.play(at, 1)
		}},
		{"before a request, less than one ahead", func(v *reserveViewer, at time.Duration) {
			v.open(at + 25*time.Second)
			v.play(at, 1)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newReserveViewer(newReserveRig(t), "tv")
			v.open(time.Minute)
			at := v.play(time.Minute, 1)
			for v.ahead(at) > 15*time.Second { // until a request is due
				at = v.play(at, 1)
			}
			v.src.take()
			tc.look(v, at)
			v.open(at)
			for range 60 {
				v.say(at, "playing")
				if got := v.ahead(at); got < 10*time.Second {
					t.Fatalf("at %v only %v are stored ahead", at, got)
				}
				at += reserveTick
			}
		})
	}
}

// A client that reads ahead of the reserve in the ordinary way skips parts of
// it too, and costs no more requests than one that does not.
func TestReserveBehindAFastClient(t *testing.T) {
	requests := func(buffer time.Duration) (n int) {
		v := newReserveViewer(newReserveRig(t), "tv")
		for at := time.Minute; at < 20*time.Minute; at += reserveTick {
			v.open(at + buffer)
			if buffer > 0 {
				v.src.set(func(s *blockSource) { s.during = func() { v.open(at + buffer + 5*time.Second) } })
			}
			n += len(v.say(at, "playing"))
		}
		return n
	}
	slow := requests(0)
	for _, buffer := range []time.Duration{10 * time.Second, 25 * time.Second, 50 * time.Second} {
		if fast := requests(buffer); fast > slow+1 {
			t.Errorf("%d requests with %v buffered, %d without", fast, buffer, slow)
		}
	}
}

// A request that stored nothing leaves nothing to count on, even when the
// client reads far ahead of the reported position.
func TestReserveAsksAgainAfterAnEmptyRequest(t *testing.T) {
	v := newReserveViewer(newReserveRig(t), "tv")
	v.open(time.Minute + 50*time.Second)
	v.src.set(func(s *blockSource) { s.errs = []error{core.ErrNotAvailable, core.ErrNotAvailable} })
	v.say(time.Minute, "playing")
	if calls := v.say(time.Minute+reserveTick, "playing"); len(calls) != 1 {
		t.Fatalf("requests after an empty one: %v", calls)
	}
}
