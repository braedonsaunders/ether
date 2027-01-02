package clusterplayback

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/remotetranscode"
)

// A player keeps reporting its position after its conversion moved from a
// lost worker to this node. The report asks the current session for a sample
// of the encoder, and there is no worker left to ask.
func TestObserveAfterUnbufferedLocalRecovery(t *testing.T) {
	started := time.Now()
	h := newSingleWorkerHarness(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), fixtureExecutionBudget(started, 10*time.Second))
	defer cancel()

	prepared := h.prepareLocalSource(t, ctx)
	q := core.HLSRequest{
		SessionID:       "unbuf-observe",
		Info:            core.MediaInfo{Duration: time.Minute, Container: "mkv", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Height: 720}}},
		SegmentDuration: 4 * time.Second,
		Decision:        core.Decision{Kind: core.DecisionTranscode, VideoCopy: false, AudioCopy: true, Container: "fmp4", SubtitleStream: -1},
	}
	held, err := h.front.StartPreparedHLS(ctx, 9, prepared, q)
	if err != nil {
		t.Fatalf("StartPreparedHLS: %v", err)
	}

	h.workerServer.Close()
	w := httptest.NewRecorder()
	held.ServeSegment(w, httptest.NewRequest(http.MethodGet, "https://public/seg2.m4s", nil).WithContext(ctx), 2)
	if w.Code != http.StatusOK || w.Body.String() != "local-seg-2" {
		t.Fatalf("segment 2 after worker loss: code=%d body=%q", w.Code, w.Body.String())
	}

	current, ok := h.front.Session(q.SessionID)
	if !ok {
		t.Fatal("the recovered session must stay available")
	}
	// The session handed out before the loss still holds the old worker.
	for name, session := range map[string]core.HLSSession{"current": current, "held": held} {
		observer, ok := session.(interface {
			Observe(context.Context) (*remotetranscode.ObservedSession, error)
		})
		if !ok {
			t.Fatalf("%s: %T cannot be observed", name, session)
		}
		if sample, err := observer.Observe(ctx); sample != nil || !errors.Is(err, ErrPending) {
			t.Errorf("%s: Observe = %v, %v; want no sample and ErrPending", name, sample, err)
		}
	}
	h.front.Stop(q.SessionID)
	_ = h.front.Tick(ctx)
}
