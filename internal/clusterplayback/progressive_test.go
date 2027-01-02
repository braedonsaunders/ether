package clusterplayback

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/placement"
	"github.com/braedonsaunders/ether/internal/remotetranscode"
)

// A converting server from before continuous streams were offered says so, and
// is never given one.
func TestContinuousStreamStaysFromAnOlderConverter(t *testing.T) {
	h := newSingleWorkerHarness(t, true)
	h.worker.o.WorkerCapabilities.HTTP = false
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	_, err := h.front.StartPreparedHLS(ctx, 9, h.prepareLocalSource(t, ctx), continuousRequest("roku", 0))
	if !errors.Is(err, remotetranscode.ErrUnsupported) || len(h.workerEncoder.requests) != 0 {
		t.Fatalf("error %v, conversions on the older server %d", err, len(h.workerEncoder.requests))
	}
}

// drainBoth has each server drain what it stopped, as the product does once a
// second.
func drainBoth(t *testing.T, h *singleWorkerHarness) {
	t.Helper()
	done := make(chan struct{})
	var drain sync.WaitGroup
	drain.Add(1)
	go func() {
		defer drain.Done()
		for {
			select {
			case <-done:
				return
			case <-time.After(100 * time.Millisecond):
				h.worker.Cleanup()
				h.front.Cleanup()
			}
		}
	}()
	t.Cleanup(func() { close(done); drain.Wait() })
}

// Plex for Roku asks for a conversion as one continuous stream.
func continuousRequest(id string, offset time.Duration) core.HLSRequest {
	return core.HLSRequest{
		SessionID:   id,
		Protocol:    core.ProtocolHTTP,
		StartOffset: offset,
		Info:        core.MediaInfo{Duration: time.Minute, Container: "mkv", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Height: 720}}},
		Decision:    core.Decision{Kind: core.DecisionTranscode, AudioCopy: true, Container: "mkv", SubtitleStream: -1},
	}
}

// half sends the first half of a stream and holds the rest back until rest is
// closed, or the request ends.
func half(rest <-chan struct{}) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "first")
		_ = http.NewResponseController(w).Flush()
		select {
		case <-rest:
			_, _ = io.WriteString(w, "second")
		case <-r.Context().Done():
			panic(http.ErrAbortHandler)
		}
	}
}

// play gets the session's stream as an app does, and reads its first half.
func play(t *testing.T, ctx context.Context, session core.HLSSession) *http.Response {
	t.Helper()
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session.(core.HTTPSession).ServeHTTP(w, r)
	}))
	t.Cleanup(app.Close)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, app.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := app.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { response.Body.Close() })
	first := make([]byte, 5)
	if _, err := io.ReadFull(response.Body, first); err != nil || string(first) != "first" {
		t.Fatalf("status %d, first half %q, err %v", response.StatusCode, first, err)
	}
	return response
}

func TestContinuousStreamIsConvertedByAnotherServer(t *testing.T) {
	h := newSingleWorkerHarness(t, true)
	rest := make(chan struct{})
	h.workerEncoder.stream = half(rest)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	session, err := h.front.StartPreparedHLS(ctx, 9, h.prepareLocalSource(t, ctx), continuousRequest("roku", 0))
	if err != nil {
		t.Fatal(err)
	}
	response := play(t, ctx, session)
	// The one request lasts as long as the film does, so it is in use for as
	// long as it is open, not only when it began.
	open := time.Now()
	for !time.Now().After(open) {
	}
	if at := session.(interface{ LastAccess() time.Time }).LastAccess(); !at.After(open) {
		t.Fatalf("an open stream was last used %s before now", time.Since(at))
	}
	close(rest)
	if second, err := io.ReadAll(response.Body); err != nil || string(second) != "second" {
		t.Fatalf("second half %q, err %v", second, err)
	}
	if got := h.workerEncoder.requests; len(got) != 1 || got[0].Protocol != core.ProtocolHTTP {
		t.Fatalf("converter got %+v", got)
	}
}

// A seek asks for a new stream from another time. Ending the old one leaves the
// play it read, so the same play is converted anew, and no start falls back to
// the server the app talks to.
func TestContinuousStreamStartsAgainOnTheConverter(t *testing.T) {
	h := newSingleWorkerHarness(t, true)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	drainBoth(t, h)
	offsets := []time.Duration{0, 30 * time.Second, 10 * time.Second, 45 * time.Second}
	prepared := h.prepareLocalSource(t, ctx)
	var last placement.Fence
	for i, offset := range offsets {
		h.front.EndContinuousStream(ctx, "roku")
		if i > 0 && i != 3 { // the third was stopped by the app itself
			if _, err := h.front.history.Lookup(ctx, placement.HistoryKey{Cluster: h.selfID.Cluster, Fence: last}); err != nil {
				t.Errorf("start %d: no receipt for the conversion before: %v", i, err)
			}
		}
		if _, alive := h.manager.Session(prepared.PlayID); !alive {
			t.Fatalf("start %d: the seek ended the play", i)
		}
		session, err := h.front.StartPreparedHLS(ctx, 9, prepared, continuousRequest("roku", offset))
		if err != nil {
			t.Fatalf("start %d: %v", i, err)
		}
		route, err := h.front.route(ctx, "roku")
		if err != nil {
			t.Fatal(err)
		}
		last = route.Fence
		w := httptest.NewRecorder()
		session.(core.HTTPSession).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://public/start.mkv", nil).WithContext(ctx))
		if w.Code != http.StatusOK || w.Body.String() != "stream" {
			t.Fatalf("start %d: %d %q", i, w.Code, w.Body)
		}
		if i == 2 {
			h.front.Stop("roku") // the app stops the transcode before it starts again
		}
	}
	got := h.workerEncoder.requests
	if len(got) != len(offsets) || got[1].StartOffset != 30*time.Second || got[3].StartOffset != 45*time.Second {
		t.Fatalf("converter got %d starts: %+v", len(got), got)
	}
	if calls := h.localRecovery.snapshotCalls(); len(calls) != 0 {
		t.Fatalf("converted here: %+v", calls)
	}
}

// One stream can't go on with another encoder: it would begin where the stream
// began. So it breaks off, as a failure and not as the end of the film, and the
// app keeps the position it has.
func TestContinuousStreamBreaksOffWithItsConverter(t *testing.T) {
	for _, mode := range []string{"connection cut", "converter silent"} {
		t.Run(mode, func(t *testing.T) {
			h := newSingleWorkerHarness(t, true)
			h.workerEncoder.stream = half(make(chan struct{}))
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			session, err := h.front.StartPreparedHLS(ctx, 9, h.prepareLocalSource(t, ctx), continuousRequest("lost", 0))
			if err != nil {
				t.Fatal(err)
			}
			response := play(t, ctx, session)
			ended := make(chan error, 1)
			go func() { _, err := io.ReadAll(response.Body); ended <- err }()
			if mode == "connection cut" {
				h.workerServer.CloseClientConnections()
				h.workerServer.Close()
			} else {
				h.silent.Store(true) // answers nothing new, and the open stream stays open
			}
			for done := false; !done; {
				select {
				case err := <-ended:
					if err == nil || ctx.Err() != nil {
						t.Fatalf("stream ended with %v, context %v", err, ctx.Err())
					}
					done = true
				case <-time.After(10 * time.Millisecond):
					_ = h.front.Tick(ctx)
				}
			}
			if failed, ok := session.(interface{ ProgressiveFailed() bool }); !ok || !failed.ProgressiveFailed() {
				t.Fatal("the broken stream does not say it failed")
			}
			again := httptest.NewRecorder()
			session.(core.HTTPSession).ServeHTTP(again, httptest.NewRequest(http.MethodGet, "https://public/start.mkv", nil).WithContext(ctx))
			if again.Code != http.StatusGone || len(h.localRecovery.snapshotCalls()) != 0 {
				t.Fatalf("asked again: %d %q, local starts %d", again.Code, again.Body, len(h.localRecovery.snapshotCalls()))
			}
		})
	}
}

func TestContinuousStreamNotYetShownGoesOnHere(t *testing.T) {
	h := newSingleWorkerHarness(t, true)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	session, err := h.front.StartPreparedHLS(ctx, 9, h.prepareLocalSource(t, ctx), continuousRequest("early", 0))
	if err != nil {
		t.Fatal(err)
	}
	h.workerServer.Close()
	w := httptest.NewRecorder()
	session.(core.HTTPSession).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://public/start.mkv", nil).WithContext(ctx))
	if w.Code != http.StatusOK || w.Body.String() != "local-stream" {
		t.Fatalf("%d %q", w.Code, w.Body)
	}
}

// A second seek can come before the converter has opened the film. The first
// conversion's place is free at once, with its receipt.
func TestContinuousStreamEndedBeforeItWasReadFreesItsPlace(t *testing.T) {
	h := newSingleWorkerHarness(t, true)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	drainBoth(t, h)
	prepared := h.prepareLocalSource(t, ctx)
	if _, err := h.front.StartPreparedHLS(ctx, 9, prepared, continuousRequest("roku", 0)); err != nil {
		t.Fatal(err)
	}
	first, err := h.front.route(ctx, "roku")
	if err != nil {
		t.Fatal(err)
	}
	// As if the converter had not yet asked for the film.
	h.front.mu.Lock()
	clear(h.front.sources)
	h.front.mu.Unlock()
	h.front.EndContinuousStream(ctx, "roku")
	record, err := h.db.Lookup(ctx, "roku")
	if err != nil || !record.Retired {
		t.Fatalf("the first conversion keeps its place: %+v %v", record, err)
	}
	if _, err := h.front.history.Lookup(ctx, placement.HistoryKey{Cluster: h.selfID.Cluster, Fence: first.Fence}); err != nil {
		t.Errorf("no receipt for the first conversion: %v", err)
	}
	if _, err := h.front.StartPreparedHLS(ctx, 9, prepared, continuousRequest("roku", 30*time.Second)); err != nil {
		t.Fatalf("the second seek: %v", err)
	}
}
