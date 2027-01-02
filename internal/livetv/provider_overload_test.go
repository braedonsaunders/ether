package livetv

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestProviderPictureSeparateOverloads(t *testing.T) {
	for _, recovering := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			h := newStepOutput(&stagedChannel{c: Channel{ID: "live"}, now: time.Now(), b: &broadcast{ctx: ctx, cancel: cancel, segment: 2 * time.Second, renditions: map[string]*broadcastRendition{}}}, 1)
			defer h.stop()
			b := h.b
			b.format.FPSNum, b.format.Height, b.format.Width, b.ladder, b.picture = 50, 2160, 3840, pictureLadder{}, libraryPicture{}
			r, _, err := b.attachRendition(t.Context(), "live", core.Decision{VideoCodec: "h264", MaxHeight: 2160, BitrateKbps: 20000}, core.ClientCaps{})
			if err != nil {
				t.Fatal(err)
			}
			defer b.releaseRendition("live", r, 0)
			run := func(speed float64, seconds int) int {
				h.runner.mu.Lock()
				r.encoder.(*stepEncoder).speed = speed
				h.runner.mu.Unlock()
				for range seconds {
					if speed < 1 {
						r.queue.mu.Lock()
						r.queue.repeats += 10
						r.queue.mu.Unlock()
					}
					time.Sleep(time.Second)
					synctest.Wait()
				}
				b.mu.Lock()
				defer b.mu.Unlock()
				return r.now.height
			}
			if got := run(.8, 50); got != 1440 {
				t.Fatalf("first overload at .80: %d", got)
			}
			if !recovering {
				if got := run(.8, 120); got != 1440 {
					t.Errorf("unhelpful resize repeated: %d", got)
				}
			} else {
				if got := run(1, 180); got != 1440 {
					t.Errorf("changed while healthy: %d", got)
				}
				if got := run(.7, 50); got != 1080 {
					t.Errorf("new overload at .70: %d", got)
				}
			}
		})
	}
}
