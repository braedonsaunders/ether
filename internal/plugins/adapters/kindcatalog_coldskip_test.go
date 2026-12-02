package adapters_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
	"modernc.org/sqlite"
)

var coldSkipQueries, coldSkipArtQueries atomic.Int64

type countingDriver struct{ driver.Driver }
type countingConn struct{ driver.Conn }

func (d countingDriver) Open(name string) (driver.Conn, error) {
	c, err := d.Driver.Open(name)
	return countingConn{c}, err
}
func (c countingConn) PrepareContext(ctx context.Context, q string) (driver.Stmt, error) {
	coldSkipQueries.Add(1)
	return c.Conn.(driver.ConnPrepareContext).PrepareContext(ctx, q)
}
func (c countingConn) QueryContext(ctx context.Context, q string, a []driver.NamedValue) (driver.Rows, error) {
	coldSkipQueries.Add(1)
	if strings.Contains(q, "plugin_item_art") {
		coldSkipArtQueries.Add(1)
	}
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, a)
}

// TestKindCatalogColdSkipKeysOnly walks a keyset cursor to an offset the way
// readPluginLibraryItems does on a cold cursor cache. With KeysOnly the skip
// steps must reach the same cursor, page and Total with far fewer queries
// (no art hydration, no projection).
func TestKindCatalogColdSkipKeysOnly(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ether.db")
	seed, err := store.OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	sql.Register("sqlitecount-coldskip", countingDriver{&sqlite.Driver{}})
	db, err := sql.Open("sqlitecount-coldskip", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	h := newKindTestHarnessDB(t, 250*time.Millisecond, nil, db)

	pluginID := "community.docs.archive"
	installStudioManifest(t, h.mgr, map[string]any{
		"id": pluginID, "version": "1.0.0", "name": "Documentary Archive",
		"ether": map[string]any{
			"protocol": 1, "kind": "content", "summary": "Adds a documentary library",
			"runtime":      map[string]any{"kind": "hosted", "entry": "dist/plugin.js"},
			"capabilities": []string{"catalog_provider", "kind_resolver"},
			"contributes": map[string]any{
				"mediaKinds": []any{map[string]any{
					"key": "documentary", "label": "Documentaries",
					"library": map[string]any{"name": "Documentaries", "card": "landscape"},
					"levels":  []any{map[string]any{"key": "film", "label": "Film", "playable": true}},
					"fields":  []any{map[string]any{"key": "topic", "type": "strings", "label": "Topic", "indexed": true}},
					"present": map[string]any{"vela": map[string]any{"type": "movies"}},
					"browse":  map[string]any{"sorts": []string{"title"}, "facets": []string{"topic"}},
					"sync":    map[string]any{"mode": "push"},
				}},
			},
		},
	}, nil)
	var lib core.Library
	for _, l := range mustListLibs(t, h.libs) {
		if l.PluginID == pluginID {
			lib = l
		}
	}
	if lib.ID == 0 {
		t.Fatal("expected plugin library")
	}
	const n = 2300
	batch := make([]core.KindItem, 0, n)
	for i := range n {
		batch = append(batch, core.KindItem{
			ID: fmt.Sprintf("d%05d", i), Level: "film", Title: fmt.Sprintf("Film %05d", i), Playable: true,
			Fields: map[string]json.RawMessage{"topic": json.RawMessage(`["Science"]`)},
		})
	}
	if _, err := h.items.KindUpsert(ctx, pluginID, "documentary", batch); err != nil {
		t.Fatal(err)
	}

	first, err := h.catalog.Browse(ctx, lib, frontend.ItemQuery{NoTotal: true}, "", 5)
	if err != nil || len(first.Items) != 5 {
		t.Fatalf("first page = %d items, err=%v", len(first.Items), err)
	}
	excluded := []core.RatingKey{first.Items[1].Key, first.Items[3].Key}

	const offset, limit = 2000, 50
	for _, tc := range []struct {
		name string
		q    frontend.ItemQuery
	}{
		{"plain", frontend.ItemQuery{}},
		{"exclude keys", frontend.ItemQuery{Filter: core.Filter{ExcludeKeys: excluded}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(keysOnly bool) (cursor string, page []core.Title, total int, skipQueries, skipArt int64) {
				coldSkipQueries.Store(0)
				coldSkipArtQueries.Store(0)
				stepQ := tc.q
				stepQ.NoTotal, stepQ.KeysOnly = true, keysOnly
				off := 0
				for off < offset {
					p, err := h.catalog.Browse(ctx, lib, stepQ, cursor, min(offset-off, 500))
					if err != nil || len(p.Items) == 0 {
						t.Fatalf("skip at %d: n=%d err=%v", off, len(p.Items), err)
					}
					off += len(p.Items)
					cursor = p.NextCursor
				}
				skipQueries, skipArt = coldSkipQueries.Load(), coldSkipArtQueries.Load()
				p, err := h.catalog.Browse(ctx, lib, tc.q, cursor, limit)
				if err != nil {
					t.Fatal(err)
				}
				return cursor, p.Items, p.Total, skipQueries, skipArt
			}
			wantCur, wantPage, wantTotal, before, beforeArt := run(false)
			gotCur, gotPage, gotTotal, after, afterArt := run(true)
			if gotCur != wantCur || gotTotal != wantTotal || len(gotPage) != len(wantPage) || len(gotPage) != limit {
				t.Fatalf("keys-only skip diverged: cursor %q vs %q, total %d vs %d, page %d vs %d",
					gotCur, wantCur, gotTotal, wantTotal, len(gotPage), len(wantPage))
			}
			for i := range gotPage {
				if gotPage[i].Key != wantPage[i].Key || gotPage[i].Title != wantPage[i].Title {
					t.Fatalf("page[%d] = %s, want %s", i, gotPage[i].Title, wantPage[i].Title)
				}
			}
			t.Logf("skip to offset %d: queries before=%d after=%d, art queries before=%d after=%d", offset, before, after, beforeArt, afterArt)
			if beforeArt == 0 || afterArt != 0 {
				t.Fatalf("keys-only skip ran %d art queries (full skip ran %d), want 0", afterArt, beforeArt)
			}
			if after >= before {
				t.Fatalf("keys-only skip issued %d queries, want fewer than the %d of the full skip", after, before)
			}
		})
	}
}
