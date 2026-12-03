package libraries

import (
	"context"
	"log/slog"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
)

// debugSink accepts Debug at every level, like the console's Logs buffer.
type debugSink struct {
	mu   sync.Mutex
	msgs []string
}

func (h *debugSink) Enabled(context.Context, slog.Level) bool { return true }
func (h *debugSink) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if r.Level == slog.LevelDebug {
		h.msgs = append(h.msgs, r.Message)
	}
	return nil
}
func (h *debugSink) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *debugSink) WithGroup(string) slog.Handler      { return h }
func (h *debugSink) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.msgs)
}

func TestDebugLogsFollowGate(t *testing.T) {
	s, _ := openService(t)
	sink := &debugSink{}
	s.log = slog.New(sink)
	t.Cleanup(func() { debuggate.Set(nil) })
	ctx := context.Background()

	mutate := func(name string) {
		t.Helper()
		lib, err := s.Create(ctx, name, core.TypeMovie, nil, "show", core.Presentations{})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SetSources(ctx, lib.ID, []string{"tmdb"}); err != nil {
			t.Fatal(err)
		}
		if err := s.Delete(ctx, lib.ID); err != nil {
			t.Fatal(err)
		}
	}

	debuggate.Set(func(context.Context) bool { return false })
	mutate("Closed")
	if n := sink.count(); n != 0 {
		t.Fatalf("gate closed: %d debug records emitted", n)
	}

	debuggate.Set(func(context.Context) bool { return true })
	mutate("Open")
	if n := sink.count(); n < 3 {
		t.Fatalf("gate open: %d debug records, want at least 3", n)
	}
}
