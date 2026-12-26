package playback

import (
	"bytes"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type retryDirectSource struct{ core.MediaSource }

func (retryDirectSource) RetryDirectPlay() bool { return true }

// healingSource serves again after the first error that it returns once it may.
type healingSource struct {
	retryDirectSource
	may  atomic.Bool
	heal func()
}

func (s *healingSource) ReadAt(p []byte, off int64) (int, error) {
	n, err := s.retryDirectSource.ReadAt(p, off)
	if err != nil && s.may.Load() {
		s.heal()
	}
	return n, err
}

// A temporary failure keeps the file. A request that begins at the failing place gets the
// error at once and can come again. One that has already sent bytes stays open and goes
// on: many players don't ask for the rest of a response that ends early.
func TestTemporaryDirectPlayFailureKeepsFile(t *testing.T) {
	a := mkv("A", 200000, 100*time.Second)
	h := newHarness(t, []*fakeRelease{a, mkv("B", 400000, 100*time.Second)}, []string{"A", "B"}, ownSource)
	ps := h.prepare(owner, movieKey, "c1")
	g := h.m.lookup(ps.ID).current()
	// Wait for background index access before replacing the test source.
	<-g.indexReady
	src := &healingSource{retryDirectSource: retryDirectSource{g.src}, heal: func() { a.setFail(0, 0, nil) }}
	g.src = src
	a.setFail(120000, 130000, core.ErrSourceUnavailable)
	srv := directPlayServer(t, h.m, ps.ID)
	kept := func() {
		t.Helper()
		st, _ := h.m.Session(ps.ID)
		if st.Resolution == nil || st.Resolution.Release.ID != "A" || st.Failovers != 0 || st.RequiresRemux {
			t.Fatalf("temporary failure replaced original representation: %+v", st)
		}
	}
	rest := map[string]string{"Range": "bytes=120000-120999"}
	if resp, _, err := get(t, srv.URL, rest); err != nil || resp.StatusCode != 503 {
		t.Fatalf("a request into the failure: %v %v", resp, err)
	}
	kept()
	src.may.Store(true)
	if _, body, err := get(t, srv.URL, nil); err != nil || !bytes.Equal(body, expected("A", 0, 200000)) {
		t.Fatalf("the response that had begun: n=%d err=%v", len(body), err)
	}
	kept()
	if resp, body, err := get(t, srv.URL, rest); err != nil || resp.StatusCode != 206 || !bytes.Equal(body, expected("A", 120000, 1000)) {
		t.Fatalf("native range retry: n=%d err=%v", len(body), err)
	}
}

func TestRetryableDirectPlayKeepsSourceDuringSlowDeliveryButHLSCanAdapt(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 80_000_000, 100*time.Second), mkv("B", 10_000_000, 100*time.Second)}, []string{"A", "B"}, func(h *harness, o *Options) { speedOpts(o) })
	ps := h.prepare(owner, movieKey, "c1")
	s := h.m.lookup(ps.ID)
	g := s.current()
	<-g.indexReady
	g.src = retryDirectSource{g.src}
	h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionDirectPlay})
	h.clock.Advance(2 * time.Second)
	feedFetches(s, 10, 64<<10, 200*time.Millisecond, h.clock.Now())
	h.m.checkSpeeds()
	h.m.checkSpeeds()
	s.speedMu.Lock()
	checks := s.slowChecks
	s.speedMu.Unlock()
	if st, _ := h.m.Session(ps.ID); checks != 0 || st.Failovers != 0 || st.RequiresRemux || st.Resolution.Release.ID != "A" {
		t.Fatalf("slow direct-play source replaced: checks=%d session=%+v", checks, st)
	}
	// The same source remains eligible for safe HLS down-failover.
	h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionRemux})
	hls := h.tr.addHLS(ps.ID)
	h.m.checkSpeeds()
	h.clock.Advance(time.Second)
	feedFetches(s, 1, 64<<10, 200*time.Millisecond, h.clock.Now())
	h.m.checkSpeeds()
	select {
	case <-hls.swapC:
	case <-time.After(3 * time.Second):
		t.Fatal("HLS adaptation was disabled")
	}
}

// failingSource answers with errors and lets half a minute pass at each, some times.
type failingSource struct {
	retryDirectSource
	times  int
	passes func()
	heal   func()
}

func (s *failingSource) ReadAt(p []byte, off int64) (int, error) {
	n, err := s.retryDirectSource.ReadAt(p, off)
	if err != nil {
		s.passes()
		if s.times--; s.times == 0 {
			s.heal()
		}
	}
	return n, err
}

// A look for another copy that finds none is no failure of a film that goes on: History
// has it as failed only when it ends.
func TestFilmThatGoesOnIsNotCalledFailed(t *testing.T) {
	for _, tc := range []struct {
		name  string
		times int
		want  int
	}{{"the source comes back", 2, 0}, {"the source stays away", 0, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			a := mkv("A", 200000, 100*time.Second)
			h := newHarness(t, []*fakeRelease{a}, []string{"A"}, ownSource)
			ps := h.prepare(owner, movieKey, "c1")
			h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionDirectPlay})
			s := h.m.lookup(ps.ID)
			g := s.current()
			<-g.indexReady
			a.setFail(120000, 130000, core.ErrSourceUnavailable)
			g.src = &failingSource{retryDirectSource: retryDirectSource{g.src}, times: tc.times,
				passes: func() { h.clock.Advance(30 * time.Second) }, heal: func() { a.setFail(0, 0, nil) }}
			var failures atomic.Int32
			defer h.m.Subscribe(func(ev Event) {
				if ev.Kind == "error" {
					failures.Add(1)
				}
			})()
			var body bytes.Buffer
			err := h.m.streamClient(t.Context(), &body, s, 0, 200000)
			if goesOn := err == nil && body.Len() == 200000; goesOn != (tc.want == 0) {
				t.Fatalf("%d bytes, %v", body.Len(), err)
			}
			if _, alive := h.m.Session(ps.ID); alive != (tc.want == 0) || int(failures.Load()) != tc.want {
				t.Fatalf("alive %v, called failed %d times, want %d", alive, failures.Load(), tc.want)
			}
		})
	}
}
