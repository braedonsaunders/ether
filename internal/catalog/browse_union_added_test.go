package catalog

import (
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// "Recently added" over all libraries reads the series without a date and
// those with a coming one beside the dated page. Both lists are short, so
// both must be ranges of the date index, not a walk through it.
func TestTitleUnionAddedSeeksEveryDateList(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	c, err := New(db, nil, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	for id, row := range []struct {
		key      core.RatingKey
		typ      core.MediaType
		released int64
		adult    int
	}{
		{core.MovieKey(1), core.TypeMovie, now.Add(-time.Hour).Unix(), 0},
		{core.ShowKey(2), core.TypeShow, now.Add(-2 * time.Hour).Unix(), 0},
		{core.ShowKey(3), core.TypeShow, now.Add(-3 * time.Hour).Unix(), 1},
	} {
		if _, err := db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title,browsable,adult,released_ts)
			VALUES(?,?,?,'Title','title',1,?,?)`, row.key, string(row.typ), id+1, row.adult, row.released); err != nil {
			t.Fatal(err)
		}
	}
	// The projection has not reached the shows yet, and their dates count.
	if _, err := db.ExecContext(ctx, `UPDATE catalog_titles SET show_added_ts=0 WHERE type='show'`); err != nil {
		t.Fatal(err)
	}
	store.CaptureStatementArgs(true)
	t.Cleanup(func() { store.CaptureStatementArgs(false) })
	req, stats := store.WithQueryStats(ctx)
	page, err := c.BrowseTitleUnion(req, core.BrowseQuery{Sort: core.SortAdded, Desc: true, Limit: 10},
		[]core.Filter{{Type: core.TypeMovie}, {Type: core.TypeShow}})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 2 || page.Items[0].Key != core.MovieKey(1) || page.Items[1].Key != core.ShowKey(2) {
		t.Fatalf("recently added: %+v", page.Items)
	}
	if store.DialectOf(db) != store.SQLite {
		return
	}
	reads := 0
	for _, stmt := range stats.Statements() {
		if !strings.Contains(stmt.SQL, "exception_keys") {
			continue
		}
		rows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+stmt.SQL, stmt.Args[0]...)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(detail, "catalog_plex_cover_show_added_ts_asc") {
				reads++
				if !strings.Contains(detail, "(type=? AND adult=? AND show_added_ts") {
					t.Errorf("walks the date index: %s", detail)
				}
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
	}
	if reads != 3 {
		t.Fatalf("%d reads of the date index, want 3", reads)
	}
}
