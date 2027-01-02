package playback

import (
	"bytes"
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestAheadStalledHeaderLeavesScrubAndCancellationFree(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		entered, disk, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		defer close(disk)
		data := make([]byte, 4096)
		src := &heldReadSource{
			previewReadSource: &previewReadSource{Reader: bytes.NewReader(data)},
			here:              []mp4Range{{0, int64(len(data))}},
			reading: func(int64) {
				close(entered)
				<-disk
			},
		}
		m, g := &Manager{}, &generation{src: src}
		index := previewIndex{source: core.KeyframeIndexMKVCues, points: []IndexPoint{{Offset: int64(len(data))}}}
		go func() { defer close(done); _, _ = m.heldPreviewSetup(ctx, g, index) }()
		<-entered
		if g.preview.headMu.TryLock() {
			g.preview.headMu.Unlock()
		} else {
			t.Error("the stalled speculative header holds the lock an interactive scrub needs")
		}
		cancel()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Error("canceling the preview still waits for the disk")
		}
	})
}

// The cache call deliberately ignores cancellation. The paired fetch context
// models Usenet's independent read-ahead lifetime and counts requests once
// the scheduler is allowed to dispatch them.
type stoppingPreviewSource struct {
	core.MediaSource
	fetching context.Context
	stop     context.CancelFunc
	reading  chan struct{}
	disk     chan struct{}
	closed   chan struct{}
}

func (s *stoppingPreviewSource) HeldFrom(_ int64, n int64) int64 { return n }
func (s *stoppingPreviewSource) HeldParts() int                  { return 1 }
func (s *stoppingPreviewSource) ReadHeldAtContext(_ context.Context, p []byte, _ int64) (int, error) {
	close(s.reading)
	<-s.disk
	return len(p), nil
}
func (s *stoppingPreviewSource) StopFetching() { s.stop() }
func (s *stoppingPreviewSource) Close() error {
	s.stop()
	close(s.closed)
	return s.MediaSource.Close()
}
func (s *stoppingPreviewSource) queueProviderRequest() (func(), <-chan int) {
	dispatch, result := make(chan struct{}), make(chan int, 1)
	go func() {
		<-dispatch
		requests := 0
		if s.fetching.Err() == nil {
			requests++
		}
		result <- requests
	}()
	return func() { close(dispatch) }, result
}

func TestStopCancelsProviderWhilePreviewReadIsStuck(t *testing.T) {
	for _, row := range []struct {
		name   string
		shared bool
	}{{"one viewer", false}, {"two viewers share a source", true}} {
		t.Run(row.name, func(t *testing.T) {
			h := newHarness(t, []*fakeRelease{mkv("A", 10000, time.Minute)}, []string{"A"})
			disk := make(chan struct{})
			unblock := func() {
				select {
				case <-disk:
				default:
					close(disk)
				}
			}
			defer unblock()
			h.m.deps.OpenResolution = func(ctx context.Context, res *core.Resolution) (core.MediaSource, error) {
				src, err := h.engine.Open(ctx, res.Release.ID, res.NZB)
				if err != nil {
					return nil, err
				}
				fetching, stop := context.WithCancel(t.Context())
				return &stoppingPreviewSource{MediaSource: src, fetching: fetching, stop: stop,
					reading: make(chan struct{}), disk: disk, closed: make(chan struct{})}, nil
			}
			first := h.prepare(friend, movieKey, "first")
			g := h.m.lookup(first.ID).current()
			src := g.src.(*stoppingPreviewSource)
			last := first
			if row.shared {
				last = h.prepare(friend, movieKey, "second")
				if h.m.lookup(last.ID).current().src != src {
					t.Fatal("the two viewers did not share a source")
				}
			}
			dispatch, requests := src.queueProviderRequest()
			defer func() {
				// Release the test scheduler on assertion failures as well.
				if dispatch != nil {
					dispatch()
				}
			}()
			readDone := make(chan struct{})
			go func() {
				defer close(readDone)
				_, _ = h.m.readHeldSpan(g.ctx, g, 0, 1)
			}()
			waitRetirementTest(t, src.reading, "speculative disk read")
			if row.shared {
				h.m.Stop(first.ID)
				next, want := src.queueProviderRequest()
				next()
				if got := <-want; got != 1 {
					t.Fatalf("provider requests for the remaining viewer = %d, want 1", got)
				}
			}
			stopped := make(chan struct{})
			go func() { defer close(stopped); h.m.Stop(last.ID) }()
			waitRetirementTest(t, stopped, "last viewer stop")
			waitRetirementTest(t, readDone, "speculative caller cancellation")
			assertRetirementOpen(t, src.closed, "source cleanup while the actual disk read is stuck")
			dispatch()
			dispatch = nil
			if got := <-requests; got != 0 {
				t.Errorf("provider requests after the last viewer stopped = %d, want 0", got)
			}
			unblock()
			waitRetirementTest(t, src.closed, "source cleanup after the disk read")
		})
	}
}
