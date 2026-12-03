package catalog_test

import (
	"context"
	"log/slog"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// debugSink accepts Debug at every level, like the console's Logs buffer.
type debugSink struct {
	mu sync.Mutex
	n  int
	// msgs holds the Debug messages seen, for the failure report.
	msgs []string
}

func (h *debugSink) Enabled(context.Context, slog.Level) bool { return true }
func (h *debugSink) Handle(_ context.Context, r slog.Record) error {
	// The search index build predates this change and logs unconditionally.
	if r.Level == slog.LevelDebug && r.Message != "catalog: title search index built" {
		h.mu.Lock()
		h.n++
		h.msgs = append(h.msgs, r.Message)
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
	srv := fakeTMDB(t)
	t.Cleanup(func() { debuggate.Set(nil) })

	var lastMsgs []string
	run := func(gateOpen bool) int {
		sink := &debugSink{}
		debuggate.Set(func(context.Context) bool { return gateOpen })
		db, err := store.OpenMemory(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		log := slog.New(sink)
		client := tmdb.New("testkey", log, tmdb.WithBaseURL(srv.URL), tmdb.WithCacheTTL(0))
		defer client.Close()
		c, err := catalog.New(db, client, config.Catalog{Language: "en-US", Region: "US", MinPopularity: 5, MinVotes: 100}, log)
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		c.SetTMDBDemand(func() catalog.TMDBDemand { return catalog.TMDBDemand{Movies: true, Shows: true} })
		if _, err := c.Search(ctx, "space", nil, 10); err != nil {
			t.Fatal(err)
		}
		if _, err := c.WarmDetails(ctx, 5); err != nil {
			t.Fatal(err)
		}
		lastMsgs = sink.msgs
		return sink.count()
	}

	if n := run(false); n != 0 {
		t.Fatalf("gate closed: %d debug records emitted: %v", n, lastMsgs)
	}
	if n := run(true); n == 0 {
		t.Fatal("gate open: no debug records emitted")
	}
}
