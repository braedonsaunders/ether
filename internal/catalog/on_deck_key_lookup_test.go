package catalog

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// On Deck looks every watched title up by its key, also on a connection that still takes
// the library for the empty one it was when the server started, as this one does. By an
// index it read all episodes of the library for each watched one.
func TestOnDeckFindsWatchedTitlesByKey(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("PostgreSQL has statistics of its own")
	}
	ctx := t.Context()
	exec := func(query string) {
		t.Helper()
		if _, err := c.db.ExecContext(ctx, query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec(`CREATE TABLE IF NOT EXISTS state_watch(user_id BIGINT NOT NULL,rating_key BIGINT NOT NULL,view_count INTEGER NOT NULL DEFAULT 0,view_offset_ns BIGINT NOT NULL DEFAULT 0,duration_ns BIGINT NOT NULL DEFAULT 0,last_viewed_at BIGINT NOT NULL DEFAULT 0,updated_at BIGINT NOT NULL DEFAULT 0,PRIMARY KEY(user_id,rating_key))`)
	exec(`CREATE TABLE IF NOT EXISTS state_continue_hidden(user_id BIGINT NOT NULL,item_key BIGINT NOT NULL,PRIMARY KEY(user_id,item_key))`)
	exec(`CREATE INDEX IF NOT EXISTS plex_deck_watch_entity_time ON state_watch(user_id,(` + store.LegacyWatchEntitySQL("rating_key") + `),last_viewed_at) WHERE rating_key>=4000000000000000 AND rating_key<5000000000000000 AND (view_offset_ns>0 OR view_count>0)`)
	now := c.now()
	var titles []core.Title
	for id := int64(1); id <= 3; id++ {
		titles = append(titles, core.Title{Key: core.ShowKey(id), Type: core.TypeShow, Title: "Series", Released: now.AddDate(-1, 0, 0), LastAirDate: now.AddDate(0, 0, -3)})
		for n := 1; n <= 5; n++ {
			titles = append(titles, core.Title{Key: core.EpisodeKey(id, 1, n), Type: core.TypeEpisode, ShowKey: core.ShowKey(id), Season: 1, Episode: n, Title: "Episode", Released: now.AddDate(0, -1, n)})
		}
	}
	titles = append(titles, core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Film", Released: now.AddDate(-1, 0, 0)})
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO state_watch(user_id,rating_key,view_count,last_viewed_at) SELECT 9,key,1,1000000000*CAST(strftime('%s','now') AS INTEGER) FROM catalog_titles WHERE type='episode' AND episode<3`)
	exec(`INSERT INTO state_watch(user_id,rating_key,view_offset_ns,duration_ns,last_viewed_at) SELECT 9,key,1,1000,1 FROM catalog_titles WHERE type='movie'`)
	// The statistics of an empty library, as every open connection has read them.
	for _, since := range []time.Time{{}, now.AddDate(0, 0, -112)} {
		stats, seen := store.WithQueryStats(ctx)
		seen.TrackAllStatements()
		page, err := c.OnDeckPageSince(stats, 9, 0, 40, core.Filter{}, false, since)
		if err != nil {
			t.Fatal(err)
		}
		var keys []core.RatingKey
		for _, item := range page.Items {
			keys = append(keys, item.Key)
		}
		slices.Sort(keys)
		want := []core.RatingKey{core.EpisodeKey(1, 1, 3), core.EpisodeKey(2, 1, 3), core.EpisodeKey(3, 1, 3)}
		if since.IsZero() {
			want = append([]core.RatingKey{core.MovieKey(1)}, want...)
		}
		if !slices.Equal(keys, want) {
			t.Errorf("since %v: on deck %v, want %v", since, keys, want)
		}
		var looked int
		for _, stmt := range seen.Statements() {
			if !strings.Contains(stmt.SQL, "WITH active") {
				continue
			}
			rows, err := c.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+stmt.SQL, make([]any, strings.Count(stmt.SQL, "?"))...)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var id, parent, unused int
				var step string
				if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
					t.Fatal(err)
				}
				table := strings.Fields(step)
				if len(table) < 2 || table[1] != "e" && table[1] != "t" && table[1] != "p" {
					continue
				}
				// The next episode of a series is searched among its children.
				if looked++; !strings.Contains(step, "INTEGER PRIMARY KEY (rowid=?)") && !strings.Contains(step, titleChildrenIndex) {
					t.Errorf("since %v: a title isn't looked up by its key: %s", since, step)
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			rows.Close()
		}
		if looked < 7 {
			t.Errorf("only %d lookups in the plan", looked)
		}
	}
}

// The lists of half-watched and of played episodes and the number of watched films start
// from the same watch rows, and find each title by its key as well. (For the films SQLite
// chose the key by itself, too, when this was written.)
func TestWatchedTitlesAreFoundByKey(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("PostgreSQL has statistics of its own")
	}
	if _, err := c.db.ExecContext(t.Context(), `CREATE TABLE IF NOT EXISTS state_watch(user_id BIGINT NOT NULL,rating_key BIGINT NOT NULL,view_count INTEGER NOT NULL DEFAULT 0,view_offset_ns BIGINT NOT NULL DEFAULT 0,PRIMARY KEY(user_id,rating_key))`); err != nil {
		t.Fatal(err)
	}
	const episodes = "e.type='episode' AND e.adult=0 AND t.type='show' AND t.browsable=1 AND t.adult=0"
	asked := map[string]string{"half-watched": "SELECT COUNT(*)" + c.resumableEpisodesFrom() + episodes, "played": "SELECT COUNT(*)" + c.playedEpisodesFrom() + episodes}
	stats, seen := store.WithQueryStats(t.Context())
	seen.TrackAllStatements()
	if _, err := c.CountWatched(stats, core.Filter{Type: core.TypeMovie}, 9); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range seen.Statements() {
		if strings.Contains(stmt.SQL, "FROM state_watch w CROSS JOIN") {
			asked["watched films"] = stmt.SQL
		}
	}
	for name, titles := range map[string]int{"half-watched": 2, "played": 2, "watched films": 1} {
		rows, err := c.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+asked[name], make([]any, strings.Count(asked[name], "?"))...)
		if err != nil {
			t.Fatal(name, err)
		}
		found := 0
		for rows.Next() {
			var id, parent, unused int
			var step string
			if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
				t.Fatal(err)
			}
			if table := strings.Fields(step)[1]; table != "e" && table != "t" {
				continue
			}
			if found++; !strings.Contains(step, "INTEGER PRIMARY KEY (rowid=?)") {
				t.Errorf("%s: a title isn't looked up by its key: %s", name, step)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		if found != titles {
			t.Errorf("%s: %d lookups in the plan, want %d", name, found, titles)
		}
	}
}
