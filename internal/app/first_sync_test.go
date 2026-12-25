package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A new server syncs as soon as setup is done, steps aside for playback, tries
// again after a failure, and stops once a sync has finished.
func TestFirstSyncRunsUntilItHasFinishedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var events []string
		event := func(what string) {
			events = append(events, fmt.Sprint(what, " ", time.Since(start).Round(time.Second)))
		}
		at := func(d time.Duration) bool { return time.Since(start) >= d }
		tries := 0
		sync := firstSync{
			log:   slog.New(slog.DiscardHandler),
			ready: func() bool { return at(time.Minute) },
			key:   func() string { return "key" },
			begin: func(context.Context) (bool, error) { return true, nil },
			streams: func(context.Context) int {
				if at(5*time.Minute) && !at(20*time.Minute) {
					return 1
				}
				return 0
			},
			sync: func(ctx context.Context) error {
				tries++
				event("begins")
				switch tries {
				case 1: // somebody plays a film meanwhile
					<-ctx.Done()
					event("steps aside")
					return ctx.Err()
				case 2:
					time.Sleep(time.Minute)
					return errors.New("network down")
				}
				time.Sleep(time.Hour)
				return nil
			},
		}
		if !sync.run(t.Context()) {
			t.Error("no sync finished")
		}
		event("done")
		// Five quiet minutes after the film was last seen playing, at 19m55s.
		want := "begins 1m0s, steps aside 5m0s, begins 24m55s, begins 40m55s, done 1h40m55s"
		if got := strings.Join(events, ", "); got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
	})
}

func TestFirstSyncLeavesAServerThatHasSyncedAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sync := firstSync{
			log: slog.New(slog.DiscardHandler), ready: func() bool { return true }, key: func() string { return "key" }, streams: func(context.Context) int { return 0 },
			begin: func(context.Context) (bool, error) { return false, nil },
			sync:  func(context.Context) error { t.Error("synced again"); return nil },
		}
		if sync.run(t.Context()) {
			t.Error("reported a sync")
		}
		sync.ready = func() bool { return false }
		sync.begin = func(context.Context) (bool, error) {
			t.Error("asked the database before setup was done")
			return false, nil
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		if sync.run(ctx) {
			t.Error("synced before setup was done")
		}
	})
}

// A sync that can't succeed is tried less and less often, and at once with another key.
func TestFirstSyncRestsLongerAfterEachFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var tries []string
		sync := firstSync{
			log: slog.New(slog.DiscardHandler), ready: func() bool { return true }, streams: func(context.Context) int { return 0 },
			begin: func(context.Context) (bool, error) { return true, nil },
			key: func() string {
				if time.Since(start) < 16*time.Hour {
					return "refused"
				}
				return "another"
			},
			sync: func(context.Context) error {
				tries = append(tries, time.Since(start).Round(time.Minute).String())
				if time.Since(start) > 16*time.Hour+10*time.Minute {
					return nil
				}
				return errors.New("key refused")
			},
		}
		if !sync.run(t.Context()) {
			t.Error("no sync finished")
		}
		const want = "0s 15m0s 1h15m0s 7h15m0s 13h15m0s 16h0m0s 16h15m0s"
		if got := strings.Join(tries, " "); got != want {
			t.Errorf("tried at %s, want %s", got, want)
		}
	})
}

// A new server goes on with a sync that a film or a restart ended, however many
// titles it has by then. One that was filled before and never finished a sync
// leaves it to the maintenance window.
func TestFirstSyncIsForNewServers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db := store.OpenTest(t)
		cat, err := catalog.New(db, nil, config.Catalog{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer cat.Close()
		exec := func(query string, args ...any) {
			t.Helper()
			if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
				t.Fatal(err)
			}
		}
		titles := 0
		fill := func(n int) {
			t.Helper()
			first := int64(core.MovieKey(0))
			exec(`WITH RECURSIVE n(i) AS (SELECT CAST(? AS BIGINT) UNION ALL SELECT i+1 FROM n WHERE i<CAST(? AS BIGINT))
				INSERT INTO catalog_titles(key,type,title) SELECT i,'movie','Film' FROM n`, first+int64(titles)+1, first+int64(n))
			titles = n
		}
		var log bytes.Buffer
		var playing atomic.Bool
		// start runs a server for 20 minutes and reports how often it began a sync.
		start := func(sync func(ctx context.Context, try int) error) (tries int, finished bool) {
			ctx, stop := context.WithTimeout(t.Context(), 20*time.Minute)
			defer stop()
			finished = firstSync{
				log: slog.New(slog.NewTextHandler(&log, nil)), begin: cat.BeginFirstSync,
				ready: func() bool { return true }, key: func() string { return "key" },
				streams: func(context.Context) int {
					if playing.Load() {
						return 1
					}
					return 0
				},
				sync: func(ctx context.Context) error { tries++; return sync(ctx, tries) },
			}.run(ctx)
			return tries, finished
		}
		untilStopped := func(ctx context.Context, _ int) error { <-ctx.Done(); return ctx.Err() }

		// The charts have brought some titles before the first sync begins, and
		// the server stops in the middle of it.
		fill(300)
		if tries, finished := start(func(ctx context.Context, try int) error { fill(1200); return untilStopped(ctx, try) }); tries != 1 || finished {
			t.Fatalf("a new server: %d tries, finished %v", tries, finished)
		}
		// After the restart it goes on, steps aside for a film, and finishes.
		if tries, finished := start(func(ctx context.Context, try int) error {
			if try == 1 {
				time.AfterFunc(time.Minute, func() { playing.Store(true) })
				time.AfterFunc(5*time.Minute, func() { playing.Store(false) })
				return untilStopped(ctx, try)
			}
			return nil
		}); tries != 2 || !finished {
			t.Fatalf("after a restart: %d tries, finished %v", tries, finished)
		}
		if n := strings.Count(log.String(), "steps aside for playback"); n != 1 {
			t.Fatalf("%d lines about the film: %s", n, &log)
		}
		exec(`INSERT INTO catalog_meta(k,v) VALUES('last_sync','1')`)
		if tries, _ := start(untilStopped); tries != 0 {
			t.Fatalf("began again after a finished sync: %d tries", tries)
		}

		// An old server's library, without a finished sync and without the note.
		exec(`DELETE FROM catalog_meta WHERE k IN ('last_sync','first_sync_begun')`)
		if tries, _ := start(untilStopped); tries != 0 {
			t.Fatalf("a filled library synced outside the window: %d tries", tries)
		}
	})
}
