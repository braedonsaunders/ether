package state_test

import (
	"context"
	"strings"
	"testing"

	_ "github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

// Watch state kept over "Start fresh" finds its film and its episode again, and leaves
// alone what the new library lacks. The question is asked for as long as one such title
// waits, so it must not walk the library.
func TestKeptWatchStateFindsItsTitle(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	const show = 1_000_000_001
	for _, title := range [][]any{
		{int64(core.MovieKey(11)), "movie", 11, 0, "tt11", 0, 0, 0},
		{int64(show), "show", 0, 700, "", 0, 0, 0},
		{int64(show + 1), "episode", 0, 0, "", show, 2, 3},
		{int64(show + 2), "episode", 0, 0, "", show, 2, 4},
		{int64(show + 3), "episode", 0, 0, "tt44", show, 2, 5},
	} {
		exec(`INSERT INTO catalog_titles(key,type,tmdb_id,tvdb,imdb,show_key,season,episode,title,sort_title) VALUES(?,?,?,?,?,?,?,?,'x','x')`, title...)
	}
	for _, kept := range [][]any{
		{-1, int(core.KindMovie), 11, 0, "", 0, 0, ""},
		{-2, int(core.KindEpisode), 0, 700, "", 2, 3, ""},
		{-3, int(core.KindEpisode), 0, 999, "", 2, 3, ""},
		{-4, int(core.KindEpisode), 0, 0, "", 9, 9, "tt44"},
		{-5, int(core.KindMovie), 11, 0, "tt12", 0, 0, ""},
	} {
		exec(`INSERT INTO state_fresh_titles(key,kind,tmdb,tvdb,imdb,season,episode,leaf_tmdb,leaf_tvdb,leaf_imdb) VALUES(?,?,?,?,?,?,?,0,0,?)`, kept...)
		exec(`INSERT INTO state_watch(user_id,rating_key,view_offset_ns,duration_ns,view_count,last_viewed_at,updated_at) VALUES(1,?,60000,600000,0,1,1)`, kept[0])
	}
	pending, err := state.AttachFreshTitles(ctx, db)
	if err != nil || !pending {
		t.Fatalf("attach: %t, %v", pending, err)
	}
	got := map[int64]bool{}
	rows, err := db.QueryContext(ctx, `SELECT rating_key FROM state_watch WHERE user_id=1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var key int64
		if err := rows.Scan(&key); err != nil {
			t.Fatal(err)
		}
		got[key] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 || !got[int64(core.MovieKey(11))] || !got[show+1] || !got[show+3] || !got[-3] || !got[-5] {
		t.Fatalf("watch state belongs to %v", got)
	}

	if store.DialectOf(db) != store.SQLite {
		return
	}
	// SQLite chooses by its statistics: these are of a library with 3.4 million titles.
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, query := range []string{
		`ANALYZE catalog_titles`,
		`DELETE FROM sqlite_stat1 WHERE tbl='catalog_titles'`,
		`INSERT INTO sqlite_stat1(tbl,idx,stat) VALUES ('catalog_titles','catalog_titles_children','3401657 32 8 2 1 1 1 1 1'),
('catalog_titles','catalog_titles_tmdb','3400000 14 6'),('catalog_titles','catalog_titles_tvdb','3400000 32'),('catalog_titles','catalog_titles_imdb','3400000 9')`,
		`ANALYZE sqlite_schema`,
	} {
		if _, err := conn.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	plan, err := conn.QueryContext(ctx, `EXPLAIN QUERY PLAN `+state.FreshMatchesSQL(store.SQLite))
	if err != nil {
		t.Fatal(err)
	}
	defer plan.Close()
	for plan.Next() {
		var id, parent, unused int
		var step string
		if err := plan.Scan(&id, &parent, &unused, &step); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(step, "SCAN p") && !strings.HasPrefix(step, "SCAN possible") || strings.HasPrefix(step, "SCAN c") ||
			strings.HasPrefix(step, "SEARCH") && (strings.Contains(step, " AUTOMATIC ") && !strings.HasPrefix(step, "SEARCH r ") || strings.Contains(step, "(type=")) {
			t.Errorf("walks the library: %s", step)
		}
	}
	if err := plan.Err(); err != nil {
		t.Fatal(err)
	}
}
