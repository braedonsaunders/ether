package catalog

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A chunk of the sync that the disk worked on for long is followed by a rest as long as
// that. No other write rests, nor a quick one.
func TestSlowBackgroundWritesRest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &Catalog{}
		background := store.WithSQLiteBackgroundWriter(t.Context())
		sync := context.WithValue(background, restingWriteKey{}, true)
		for _, v := range []struct {
			name         string
			ctx          context.Context
			worked, rest time.Duration
		}{
			{"slow", sync, 3 * time.Second, 3 * time.Second},
			{"quick", sync, slowChunk, 0},
			{"a person's", t.Context(), 3 * time.Second, 0},
			{"another background", background, 3 * time.Second, 0},
		} {
			began := time.Now()
			if err := c.restAfter(v.ctx, v.worked); err != nil || time.Since(began) != v.rest {
				t.Errorf("%s write: rested %v, %v; want %v", v.name, time.Since(began), err, v.rest)
			}
		}
		stopped, stop := context.WithCancel(sync)
		stop()
		if err := c.restAfter(stopped, time.Hour); !errors.Is(err, context.Canceled) {
			t.Errorf("a rest goes on after its end: %v", err)
		}
	})
}

// Before its turn a sync reads what tells it that a title is as it was. The search's
// entries of a title are many, and only read when they will move.
func TestSyncReadsBeforeItsTurn(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("PostgreSQL has more than one writer")
	}
	stored := counterMovies(1, 3, "Harbour")
	if err := c.upsertMany(t.Context(), stored, upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	ahead := func(ctx context.Context, votes int) (facts, search bool) {
		t.Helper()
		ctx, stats := store.WithQueryStats(ctx)
		stats.TrackAllStatements()
		var titles []savedTitle
		for _, s := range stored {
			titles = append(titles, savedTitle{key: s.Key, title: s.Title, year: s.Year, popularity: s.Popularity, votes: s.VoteCount + votes})
		}
		titles = append(titles, savedTitle{key: core.MovieKey(999), title: "New"})
		c.readTitlesAhead(ctx, titles)
		for _, statement := range stats.Statements() {
			facts = facts || strings.Contains(statement.SQL, "catalog_release_names")
			search = search || strings.Contains(statement.SQL, "catalog_search_postings")
		}
		return facts, search
	}
	background := store.WithSQLiteBackgroundWriter(t.Context())
	if facts, search := ahead(background, 0); !facts || search {
		t.Errorf("as they were: read their facts %t, their entries in the search %t", facts, search)
	}
	if facts, search := ahead(background, 5000); !facts || !search {
		t.Errorf("with many more votes: read their facts %t, their entries in the search %t", facts, search)
	}
	if facts, _ := ahead(t.Context(), 0); facts {
		t.Error("somebody's own write reads everything twice")
	}
}

// So does everything that brings titles again behind the server: a sync's pages, and the
// charts that are read every hour, each with 200 titles.
func TestListsReadBeforeTheirTurn(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("PostgreSQL has more than one writer")
	}
	stored := counterMovies(1, 3, "Harbour")
	if err := c.upsertMany(t.Context(), stored, upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	for name, write := range map[string]func(context.Context) error{
		"a page of the sync": func(ctx context.Context) error { return c.upsertMany(ctx, stored, upsertOpts{browsable: true}) },
		"a chart":            func(ctx context.Context) error { return c.upsertSummaryBatch(ctx, stored, false, false) },
	} {
		ctx, stats := store.WithQueryStats(store.WithSQLiteBackgroundWriter(t.Context()))
		stats.TrackAllStatements()
		if err := write(ctx); err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(stats.Statements(), func(s store.StatementStat) bool { return strings.HasPrefix(s.SQL, "SELECT SUM(n) FROM (") }) {
			t.Errorf("%s reads nothing before its turn", name)
		}
	}
}

// The first sync of a server goes without a rest, every later one with.
func TestFirstSyncDoesNotRest(t *testing.T) {
	c := newChunkTestCatalog(t)
	rests := func() bool { return c.resting(t.Context()).Value(restingWriteKey{}) != nil }
	if rests() {
		t.Error("the first sync rests")
	}
	if err := c.setMeta(t.Context(), "last_sync", "1766600000"); err != nil {
		t.Fatal(err)
	}
	if !rests() {
		t.Error("a later sync does not rest")
	}
}

// A database that somebody else holds for longer than SQLite waits does not end a sync:
// the write is tried again until it is stored, or the sync ends. Other writes report it.
func TestSyncWritesAgainAfterABusyDatabase(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("PostgreSQL has no such lock")
	}
	busy := func(times int) func(context.Context) error {
		return func(context.Context) error {
			if times--; times >= 0 {
				return errors.New("database is locked (5) (SQLITE_BUSY)")
			}
			return nil
		}
	}
	if !store.IsDatabaseWriteContention(busy(1)(t.Context())) {
		t.Fatal("the fixture is no longer a locked database")
	}
	if err := c.retryCatalogWrite(untilWritten(t.Context()), busy(2)); err != nil {
		t.Errorf("a sync's write: %v", err)
	}
	if err := c.retryCatalogWrite(t.Context(), busy(1)); err == nil {
		t.Error("another write hid that the database was locked")
	}
	ctx, stop := context.WithCancel(untilWritten(t.Context()))
	time.AfterFunc(10*time.Millisecond, stop)
	if err := c.retryCatalogWrite(ctx, busy(1<<30)); !errors.Is(err, context.Canceled) {
		t.Errorf("after the end of the sync: %v", err)
	}
}
