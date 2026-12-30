package livetv

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestProviderPictureReturn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		h := newStepOutput(&stagedChannel{c: Channel{ID: "live"}, now: time.Now(), b: &broadcast{ctx: ctx, cancel: cancel, segment: 2 * time.Second, renditions: map[string]*broadcastRendition{}}}, 1)
		defer h.stop()
		b := h.b
		b.format.FPSNum, b.ladder, b.picture = 50, pictureLadder{}, libraryPicture{}
		r, _, err := b.attachRendition(t.Context(), "live", core.Decision{VideoCodec: "h264", MaxHeight: 1080, BitrateKbps: 12000}, core.ClientCaps{})
		if err != nil {
			t.Fatal(err)
		}
		defer b.releaseRendition("live", r, 0)
		load := func() {
			for range 50 {
				h.runner.mu.Lock()
				r.encoder.(*stepEncoder).speed = .7
				h.runner.mu.Unlock()
				r.queue.mu.Lock()
				r.queue.repeats += 10
				r.queue.mu.Unlock()
				time.Sleep(time.Second)
				synctest.Wait()
			}
		}
		load()
		b.mu.Lock()
		reduced := r.now.height
		b.mu.Unlock()
		if reduced >= 1080 {
			t.Fatal("did not shrink")
		}
		h.runner.mu.Lock()
		r.encoder.(*stepEncoder).speed = 1.0
		h.runner.mu.Unlock()
		time.Sleep(3*time.Minute + 30*time.Second)
		r.queue.mu.Lock()
		r.queue.frames = append(r.queue.frames, make([]broadcastQueuedFrame, 20)...)
		r.queue.mu.Unlock()
		time.Sleep(time.Second)
		synctest.Wait()
		r.queue.mu.Lock()
		r.queue.frames = r.queue.frames[:len(r.queue.frames)-20]
		r.queue.mu.Unlock()
		time.Sleep(4 * time.Minute)
		synctest.Wait()
		b.mu.Lock()
		if r.now.height != reduced {
			t.Error("returned too soon")
		}
		b.mu.Unlock()
		time.Sleep(time.Hour)
		synctest.Wait()
		b.mu.Lock()

		if r.now.height != 1080 {
			t.Errorf("1080 lowered to %d, after 1 hour free still %d, busy %v", reduced, r.now.height, r.busy)
		}
		b.mu.Unlock()
		// The original size still overloads the card. A second long recovery
		// must not send the viewer back through the same interruption.
		load()
		h.runner.mu.Lock()
		r.encoder.(*stepEncoder).speed = 1.0
		tries := h.runner.tries
		h.runner.mu.Unlock()
		time.Sleep(time.Hour)
		synctest.Wait()
		b.mu.Lock()
		if r.now.height != reduced {
			t.Errorf("failed return did not stay at %d", reduced)
		}
		b.mu.Unlock()
		h.runner.mu.Lock()
		defer h.runner.mu.Unlock()
		if h.runner.tries != tries {
			t.Error("tried a second return")
		}
	})
}
