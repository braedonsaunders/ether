package clusterplayback

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func muxedSubtitleRequest(session string, subtitle int) core.HLSRequest {
	return core.HLSRequest{
		SessionID: session,
		Info: core.MediaInfo{Duration: time.Minute, Container: "mkv", Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "hevc", Height: 2160},
			{Index: 1, Type: "audio", Codec: "aac"},
			{Index: 2, Type: "subtitle", Codec: "subrip"},
			{Index: 3, Type: "subtitle", Codec: "ass"},
		}},
		SegmentDuration: 4 * time.Second,
		Decision:        core.Decision{Kind: core.DecisionTranscode, AudioCopy: true, Container: "mkv", AudioStream: 1, SubtitleStream: subtitle},
	}
}

func serveSegment(ctx context.Context, s core.HLSSession, n int) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	s.ServeSegment(w, httptest.NewRequest(http.MethodGet, "https://public/seg.mkv", nil).WithContext(ctx), n)
	return w
}

// Picking another track, or none, restarts the conversion under the same
// session. Each start must reach the worker with the new selection.
func TestMuxedSubtitleChangeReachesWorker(t *testing.T) {
	started := time.Now()
	h := newSingleWorkerHarness(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), fixtureExecutionBudget(started, 10*time.Second))
	defer cancel()
	want := []int{2, 3, -1, 2}
	for i, subtitle := range want {
		// Retiring a conversion releases its source, so each start prepares one.
		prepared, err := h.front.PrepareSource(ctx, h.selfID, PrepareRequest{
			Operation: fmt.Sprintf("prepare-%d", i), Viewer: 9, Key: core.MovieKey(1),
			Caps: core.ClientCaps{ClientID: "localfb"}, Protocol: "hls",
		})
		if err != nil {
			t.Fatalf("subtitle %d: prepare: %v", subtitle, err)
		}
		q := muxedSubtitleRequest("subtitle-change", subtitle)
		q.StartOffset = time.Duration(i) * 8 * time.Second
		session, err := h.front.StartPreparedHLS(ctx, 9, prepared, q)
		if err != nil {
			t.Fatalf("subtitle %d: %v", subtitle, err)
		}
		if w := serveSegment(ctx, session, 0); w.Code != http.StatusOK {
			t.Fatalf("subtitle %d: segment status %d", subtitle, w.Code)
		}
		h.front.Stop(q.SessionID)
		// A restart before the worker proves the old encoder ended is refused
		// and runs locally, whatever the selection.
		for {
			h.worker.Cleanup()
			h.front.Cleanup()
			_ = h.front.Tick(ctx)
			if old, err := h.front.o.Placement.Lookup(ctx, q.SessionID); err == nil && old.Retired {
				break
			}
			if ctx.Err() != nil {
				t.Fatalf("subtitle %d: old conversion did not retire", subtitle)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	h.workerEncoder.mu.Lock()
	defer h.workerEncoder.mu.Unlock()
	if len(h.workerEncoder.requests) != len(want) {
		t.Fatalf("worker starts = %d, want %d", len(h.workerEncoder.requests), len(want))
	}
	for i, q := range h.workerEncoder.requests {
		if q.Decision.SubtitleStream != want[i] || q.StartOffset != time.Duration(i)*8*time.Second {
			t.Errorf("start %d: subtitle %d at %v", i, q.Decision.SubtitleStream, q.StartOffset)
		}
	}
	if n := len(h.localRecovery.snapshotCalls()); n != 0 {
		t.Errorf("changing a subtitle started %d local recoveries", n)
	}
}

func TestWorkerLossKeepsMuxedSubtitle(t *testing.T) {
	started := time.Now()
	h := newSingleWorkerHarness(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), fixtureExecutionBudget(started, 10*time.Second))
	defer cancel()
	prepared := h.prepareLocalSource(t, ctx)
	q := muxedSubtitleRequest("subtitle-loss", 3)
	session, err := h.front.StartPreparedHLS(ctx, 9, prepared, q)
	if err != nil {
		t.Fatal(err)
	}
	if w := serveSegment(ctx, session, 0); w.Code != http.StatusOK {
		t.Fatalf("remote segment: %d", w.Code)
	}
	h.workerServer.Close()
	if w := serveSegment(ctx, session, 2); w.Code != http.StatusOK || w.Body.String() != "local-seg-2" {
		t.Fatalf("segment after worker loss: %d %q", w.Code, w.Body.String())
	}
	calls := h.localRecovery.snapshotCalls()
	if len(calls) != 1 || calls[0].req.Decision.SubtitleStream != 3 || calls[0].req.Decision.Container != "mkv" {
		t.Fatalf("local recovery lost the subtitle: %+v", calls)
	}
	h.front.Stop(q.SessionID)
	_ = h.front.Tick(ctx)
}
