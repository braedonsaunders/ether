package personalize

import (
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// After an update neither shared nor personal suggestions may be ready.
func TestColdViewerHomeReportsPendingUntilModelBuilt(t *testing.T) {
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	h, _ := newServerRows(t, 20*time.Millisecond, func(int32) int { return 12 }, func(*builder) { <-gate })
	defer release()
	viewer := &core.User{ID: 13}
	h.finish(viewer.ID, movieKey(0, 1), testNow.Add(-24*time.Hour))
	hc := hubContext(testNow, core.DeviceTV)
	home := func(observe bool) map[string]int {
		t.Helper()
		ctx := t.Context()
		pending, later := false, false
		if observe {
			ctx = core.WithHomeWorkLater(core.WithHomePageWorkPending(ctx, func() { pending = true }), func() { later = true })
		}
		hubs, err := h.e.HomeHubsFor(ctx, viewer, hc, 12)
		if err != nil {
			t.Fatal(err)
		}
		if observe && (!pending || later) {
			t.Fatalf("cold Home pending=%t later=%t", pending, later)
		}
		rows := map[string]int{}
		for _, hub := range hubs {
			rows[hub.ID] = len(hub.Items)
		}
		return rows
	}
	cold := home(false)
	observed := home(true)
	f := h.e.ensureModel(viewer.ID)
	release()
	<-f.done
	if f.err != nil {
		t.Fatal(f.err)
	}
	warm := home(false)
	if cold["home.trending"] != 0 || observed["home.trending"] != 0 || warm["home.trending"] == 0 {
		t.Fatalf("cold %v, observed %v, warm %v", cold, observed, warm)
	}
}
