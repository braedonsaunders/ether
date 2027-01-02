package clusterplayback

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A new start of a session whose conversion this server does not hold, as after
// the app moved behind a balancer, ends that one and gets the worker again.
func TestRestartTakesTheWorkerFromTheOldConversion(t *testing.T) {
	h := newSingleWorkerHarness(t, true)
	ctx, cancel := context.WithCancel(t.Context())
	prepared := h.prepareLocalSource(t, ctx)
	q := core.HLSRequest{
		SessionID:       "restart-1",
		Info:            core.MediaInfo{Duration: time.Minute, Container: "mkv", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Height: 720}}},
		SegmentDuration: 4 * time.Second,
		Decision:        core.Decision{Kind: core.DecisionTranscode, AudioCopy: true, Container: "mpegts", SubtitleStream: -1},
	}
	if _, err := h.front.StartPreparedHLS(ctx, 9, prepared, q); err != nil {
		t.Fatalf("first start: %v", err)
	}
	old, err := h.db.Lookup(ctx, q.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	// To a server that did not start it, this is how another's conversion looks.
	h.front.mu.Lock()
	delete(h.front.executions, q.SessionID)
	h.front.mu.Unlock()
	// Its owner's maintenance goes on meanwhile.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			_ = h.front.Tick(ctx)
			h.worker.Cleanup()
			h.front.Cleanup()
			time.Sleep(10 * time.Millisecond)
		}
	}()
	defer func() { cancel(); <-done }()
	// The other server opens its own source. This one manager stands for both,
	// so a second client name keeps the two apart.
	again, err := h.front.PrepareSource(ctx, h.selfID, PrepareRequest{Operation: "restart", Viewer: 9, Key: core.MovieKey(1), Caps: core.ClientCaps{ClientID: "localfb-again"}, Protocol: "hls"})
	if err != nil {
		t.Fatalf("second source: %v", err)
	}
	if _, err := h.front.StartPreparedHLS(ctx, 9, again, q); err != nil {
		t.Fatalf("second start: %v", err)
	}
	now, err := h.db.Lookup(ctx, q.SessionID)
	if err != nil || now.Retired || now.Generation != old.Generation+1 {
		t.Fatalf("generation %d after %d, retired %v, %v", now.Generation, old.Generation, now.Retired, err)
	}
}

// A conversion whose end nobody proves holds up one restart, not each of them.
func TestRestartWaitsForAnOldConversionOnce(t *testing.T) {
	h := newSingleWorkerHarness(t, true)
	prepared := h.prepareLocalSource(t, t.Context())
	q := core.HLSRequest{
		SessionID:       "restart-2",
		Info:            core.MediaInfo{Duration: time.Minute, Container: "mkv", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Height: 720}}},
		SegmentDuration: 4 * time.Second,
		Decision:        core.Decision{Kind: core.DecisionTranscode, AudioCopy: true, Container: "mpegts", SubtitleStream: -1},
	}
	if _, err := h.front.StartPreparedHLS(t.Context(), 9, prepared, q); err != nil {
		t.Fatal(err)
	}
	h.front.mu.Lock()
	x := h.front.executions[q.SessionID]
	delete(h.front.executions, q.SessionID)
	h.front.mu.Unlock()
	defer func() {
		h.front.mu.Lock()
		h.front.executions[q.SessionID] = x
		h.front.mu.Unlock()
	}()
	// The first wait seals it. It is cut short here: nothing proves its end.
	first, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if !h.front.endPredecessor(first, 9, q.SessionID) {
		t.Fatal("the first restart did not wait for the old conversion")
	}
	if h.front.endPredecessor(t.Context(), 9, q.SessionID) {
		t.Fatal("the second restart waited again")
	}
	if old, err := h.db.Lookup(t.Context(), q.SessionID); err != nil || old.Retired {
		t.Fatalf("the test's conversion ended: %v, %v", old.Retired, err)
	}
	route, err := h.front.route(t.Context(), q.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	gate, err := h.front.readOperationGate(t.Context(), operationKey{h.front.o.Self.Cluster, q.SessionID, route.Fence.Generation})
	if err != nil || gate.Gate.Seal == nil || gate.Gate.Seal.Actor != h.front.o.Self {
		t.Fatalf("no seal of this server: %v", err)
	}
}
