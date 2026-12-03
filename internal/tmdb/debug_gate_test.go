package tmdb

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/debuggate"
)

// debugSink accepts Debug at every level, like the console's Logs buffer.
type debugSink struct {
	mu sync.Mutex
	n  int
}

func (h *debugSink) Enabled(context.Context, slog.Level) bool { return true }
func (h *debugSink) Handle(_ context.Context, r slog.Record) error {
	if r.Level == slog.LevelDebug {
		h.mu.Lock()
		h.n++
		h.mu.Unlock()
	}
	return nil
}
func (h *debugSink) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *debugSink) WithGroup(string) slog.Handler      { return h }
func (h *debugSink) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.n
}

func TestDebugLogsFollowGate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"genres":[{"id":28,"name":"Action"}]}`)
	}))
	defer srv.Close()
	t.Cleanup(func() { debuggate.Set(nil) })
	ctx := context.Background()

	run := func(gateOpen bool) int {
		sink := &debugSink{}
		debuggate.Set(func(context.Context) bool { return gateOpen })
		c := New("testkey", slog.New(sink), WithBaseURL(srv.URL))
		defer c.Close()
		for i := 0; i < 2; i++ { // a miss, then a cache hit
			if _, err := c.Genres(ctx, "movie"); err != nil {
				t.Fatal(err)
			}
		}
		return sink.count()
	}

	if n := run(false); n != 0 {
		t.Fatalf("gate closed: %d debug records emitted", n)
	}
	if n := run(true); n < 2 {
		t.Fatalf("gate open: %d debug records, want at least 2", n)
	}
}
