package debrid

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestTorBoxHostAdmissionGivesPlaybackTheNextSlot(t *testing.T) {
	const host = "nexus.example"
	const origin = "https://" + host
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	h := &torBoxMediaHost{next: time.Now().Add(time.Hour), changed: make(chan struct{})}
	b := &torBoxMediaBudget{hosts: map[string]*torBoxMediaHost{host: h}}
	type result struct {
		request *http.Request
		err     error
	}
	results := make(chan result, 2)
	start := func(ctx context.Context) *http.Request {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/file", nil)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			_, err := b.admit(req, host, origin, time.Now)
			results <- result{req, err}
		}()
		return req
	}
	waitForQueue := func(n int) {
		t.Helper()
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			b.mu.Lock()
			waiting := len(h.waiters)
			b.mu.Unlock()
			if waiting == n {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("queued %d requests, want %d", waiting, n)
			case <-tick.C:
			}
		}
	}

	background := start(core.WithUnattendedMedia(ctx))
	waitForQueue(1)
	playback := start(ctx)
	waitForQueue(2)

	b.mu.Lock()
	h.next = time.Time{}
	h.signal()
	b.mu.Unlock()

	for _, want := range []*http.Request{playback, background} {
		select {
		case got := <-results:
			if got.err != nil || got.request != want {
				t.Fatalf("admission = %p, %v; want %p admitted", got.request, got.err, want)
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for admission")
		}
	}
}
