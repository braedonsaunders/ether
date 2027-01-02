package personalize

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// showHomes records n Homes of a viewer over so many days before testNow, and some rows of
// other screens in the older tables. A title comes several times on a day, in one Home and
// in different ones, and a Home can have been shown shortly before its window.
func showHomes(t *testing.T, s *sqlStore, random *rand.Rand, viewer int64, n, days int) {
	t.Helper()
	ctx := t.Context()
	hubs := map[string]string{"home.hiddengems": KindHiddenGems, "movie.top10": KindTop10, "tv.because.4": KindBecause, "home.because.7": KindBecause,
		"home.continue": KindContinue, "tv.upnext": KindUpNext, "collection.abc": KindCollectionPrefix + "abc"}
	apps := []string{"plex", "jellyfin"}
	for range n {
		at := testNow.Add(-time.Duration(random.Int64N(int64(days) * int64(24*time.Hour))))
		window := at.UnixNano() / int64(homeImpressionWindow)
		at = at.Add(-time.Duration(random.Int64N(int64(50 * time.Minute))))
		var shown []homeObservation
		for hub, kind := range hubs {
			o := homeObservation{Day: dayOf(at, s.loc), At: ms(at) - random.Int64N(5000), App: apps[random.IntN(2)], Session: "s", Hub: hub, Kind: kind,
				Title: "Row " + hub, Surface: "home", Position: random.IntN(6), Home: random.IntN(3) > 0, Recommendation: recommendationKind(kind)}
			for range random.IntN(9) {
				o.Keys = append(o.Keys, movieKey(0, random.IntN(40)))
			}
			if random.IntN(9) == 0 {
				o.Keys = append(o.Keys, 0)
			}
			shown = append(shown, o)
		}
		payload, err := json.Marshal(shown)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO personalize_home_impressions(user_id,window_id,observed_at,payload) VALUES(?,?,?,?) ON CONFLICT DO NOTHING`,
			viewer, window, ms(at), string(payload)); err != nil {
			t.Fatal(err)
		}
		at = testNow.Add(-time.Duration(random.Int64N(int64(days) * int64(24*time.Hour))))
		for hub, kind := range hubs {
			if random.IntN(4) > 0 {
				continue
			}
			key := movieKey(0, random.IntN(40))
			if _, err := s.db.ExecContext(ctx, `INSERT INTO personalize_item_impressions(user_id,day,item_key,hub_id,kind,first_at,last_at) VALUES(?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
				viewer, dayOf(at, s.loc), int64(key), hub, kind, ms(at), ms(at)); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.ExecContext(ctx, `INSERT INTO personalize_row_impressions(user_id,day,hub_id,kind,first_at,last_at) VALUES(?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
				viewer, dayOf(at, s.loc), hub, kind, ms(at), ms(at)); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// What was shown on how many days is what asking for every single title gives.
func TestShownDaysAreTheCountedOnes(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	loc := time.FixedZone("east", 9*3600)
	s := &sqlStore{db: db, loc: loc}
	random := rand.New(rand.NewPCG(3, 8))
	for viewer := range int64(4) {
		showHomes(t, s, random, viewer+1, 60, 12)
	}
	table := func(query string, args ...any) map[string]float64 {
		t.Helper()
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]float64{}
		for rows.Next() {
			var key string
			var n float64
			if err := rows.Scan(&key, &n); err != nil {
				t.Fatal(err)
			}
			out[key] = n
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	const exposures = `FROM (SELECT user_id,item_key,day,last_at,kind FROM personalize_item_impressions
		UNION ALL SELECT user_id,item_key,day,observed_at,kind FROM personalize_home_items) e`
	const kinds = `FROM (SELECT user_id,kind,hub_id,day,last_at FROM personalize_row_impressions
		UNION ALL SELECT user_id,kind,hub_id,day,observed_at FROM personalize_home_rows) e`
	for _, back := range []time.Duration{20 * 24 * time.Hour, 5*24*time.Hour + 7*time.Hour, 90 * time.Minute} {
		since := testNow.Add(-back)
		for viewer := range int64(6) { // two of them have seen nothing
			want := table(`SELECT CAST(item_key AS TEXT),COUNT(DISTINCT day) `+exposures+` WHERE user_id=? AND last_at>=? AND kind NOT IN (?,?) GROUP BY item_key`,
				viewer, ms(since), KindContinue, KindUpNext)
			shown, err := s.shownDays(ctx, viewer, since)
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]float64{}
			for key, n := range shown {
				got[fmt.Sprint(int64(key))] = float64(n)
			}
			if !maps.Equal(got, want) {
				t.Errorf("viewer %d since %v: %d titles %v, want %d %v", viewer, back, len(got), got, len(want), want)
			}
		}
		byKind, err := s.kindShows(ctx, since)
		if err != nil {
			t.Fatal(err)
		}
		bySurface, err := s.surfaceShows(ctx, since)
		if err != nil {
			t.Fatal(err)
		}
		flat := func(of map[int64]map[string]float64) map[string]float64 {
			out := map[string]float64{}
			for viewer, counts := range of {
				for key, n := range counts {
					out[fmt.Sprintf("%d|%s", viewer, key)] = n
				}
			}
			return out
		}
		if want := table(`SELECT CAST(user_id AS TEXT)||'|'||kind,COUNT(DISTINCT day) `+kinds+` WHERE last_at>=? GROUP BY user_id,kind`, ms(since)); !maps.Equal(flat(byKind), want) {
			t.Errorf("since %v: kinds %v, want %v", back, flat(byKind), want)
		}
		if want := table(`SELECT who,COUNT(DISTINCT day) FROM (SELECT CAST(user_id AS TEXT)||'|'||CASE WHEN hub_id LIKE 'movie.%' THEN 'movies' WHEN hub_id LIKE 'tv.%' THEN 'shows' ELSE 'home' END||'|'||kind AS who,day `+
			kinds+` WHERE last_at>=?) q GROUP BY who`, ms(since)); !maps.Equal(flat(bySurface), want) {
			t.Errorf("since %v: surfaces %v, want %v", back, flat(bySurface), want)
		}
	}
	seen, err := s.lastSeen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	last := map[string]float64{}
	for viewer, at := range seen {
		last[fmt.Sprint(viewer)] = float64(ms(at))
	}
	if want := table(`SELECT CAST(user_id AS TEXT),MAX(last_at) FROM (SELECT user_id,last_at FROM personalize_row_impressions
		UNION ALL SELECT user_id,observed_at FROM personalize_home_impressions) e GROUP BY user_id`); !maps.Equal(last, want) {
		t.Errorf("last seen %v, want %v", last, want)
	}
}

// openHomes is a database in a file, where SQLite has a log, with Homes of two viewers.
// logIsFree reports whether nobody reads from that log: only then it can be emptied.
func openHomes(t *testing.T) (*sqlStore, map[int64]int, func() bool) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ether.db")
	db, err := store.OpenPath(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := &sqlStore{db: db, loc: time.UTC}
	random := rand.New(rand.NewPCG(5, 1))
	showHomes(t, s, random, 1, 3*homesAtOnce, 20)
	showHomes(t, s, random, 2, 20, 20)
	homes := map[int64]int{}
	for viewer := range int64(2) {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM personalize_home_impressions WHERE user_id=?`, viewer+1).Scan(&n); err != nil {
			t.Fatal(err)
		}
		homes[viewer+1] = n
	}
	// It never waits for a reader.
	other, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	other.SetMaxOpenConns(1)
	t.Cleanup(func() { other.Close() })
	return s, homes, func() bool {
		t.Helper()
		// Something new is in the log, or there would be nothing to read from.
		if _, err := other.Exec(`UPDATE personalize_home_impressions SET observed_at=observed_at WHERE user_id=2`); err != nil {
			t.Fatal(err)
		}
		var busy, frames, copied int
		if err := other.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &frames, &copied); err != nil {
			t.Fatal(err)
		}
		return busy == 0
	}
}

// Whoever waits for a page goes first, and the database's log can be emptied, while the
// weeks of a viewer are counted: each text is read once, in short reads with nothing open
// between them.
func TestCountingWhatWasShownHoldsNothingUp(t *testing.T) {
	for name, count := range map[string]func(context.Context, *sqlStore) error{
		"shown days": func(ctx context.Context, s *sqlStore) error {
			_, err := s.shownDays(ctx, 1, testNow.AddDate(0, 0, -30))
			return err
		},
		"shown kinds": func(ctx context.Context, s *sqlStore) error {
			_, _, err := s.shows(ctx, testNow.AddDate(0, 0, -30))
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, homes, logIsFree := openHomes(t)
			pieces, busy := 0, 0
			forget := store.CountPeople(s.db, func() bool {
				pieces++
				if !logIsFree() {
					busy++
				}
				return false
			})
			defer forget()
			ctx, stats := store.WithQueryStats(t.Context())
			stats.TrackAllStatements()
			if err := count(ctx, s); err != nil {
				t.Fatal(err)
			}
			want := homes[1]
			if name == "shown kinds" {
				want += homes[2]
			}
			texts, reads := int64(0), int64(0)
			for _, stmt := range stats.Statements() {
				if strings.Contains(stmt.SQL, "personalize_home_items") || strings.Contains(stmt.SQL, "personalize_home_rows") {
					t.Errorf("takes the texts apart in the database: %s", stmt.SQL)
				}
				if strings.Contains(stmt.SQL, "payload") {
					texts, reads = texts+stmt.Rows, reads+stmt.Count
				}
			}
			if texts != int64(want) {
				t.Errorf("%d texts read for %d Homes", texts, want)
			}
			if reads < int64(want/homesAtOnce) {
				t.Errorf("%d Homes in %d reads", want, reads)
			}
			if pieces < want/homesAtOnce {
				t.Errorf("looked %d times whether somebody waits", pieces)
			}
			if free := pieces - busy; free < want/homesAtOnce {
				t.Errorf("the log could be emptied %d times in %d reads", free, reads)
			}
		})
	}
}

// A count that is broken off lets go of the log at once, also in the middle of a read.
func TestCountingWhatWasShownCanBeBrokenOff(t *testing.T) {
	for _, after := range []int{1, 2, homesAtOnce / 2, 2 * homesAtOnce} {
		s, _, logIsFree := openHomes(t)
		ctx, cancel := context.WithCancel(t.Context())
		looked := 0
		forget := store.CountPeople(s.db, func() bool {
			if looked++; looked == after {
				cancel()
			}
			return false
		})
		if _, err := s.shownDays(ctx, 1, testNow.AddDate(0, 0, -30)); !errors.Is(err, context.Canceled) {
			t.Errorf("broken off at look %d: %v", after, err)
		}
		if looked < after {
			t.Errorf("only looked %d times whether somebody waits", looked)
		}
		forget()
		if !logIsFree() {
			t.Errorf("broken off at look %d: the log is still held", after)
		}
	}
}

// While somebody waits, a read ends after the text it is at. It still comes to its end.
func TestCountingWhatWasShownEndsAReadWhenSomebodyComes(t *testing.T) {
	s, homes, _ := openHomes(t)
	want, err := s.shownDays(t.Context(), 1, testNow.AddDate(0, 0, -30))
	if err != nil {
		t.Fatal(err)
	}
	looks := 0
	forget := store.CountPeople(s.db, func() bool { looks++; return looks%7 == 0 })
	defer forget()
	ctx, stats := store.WithQueryStats(t.Context())
	stats.TrackAllStatements()
	got, err := s.shownDays(ctx, 1, testNow.AddDate(0, 0, -30))
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("%d titles, want %d: %v", len(got), len(want), err)
	}
	for _, stmt := range stats.Statements() {
		if strings.Contains(stmt.SQL, "payload") && stmt.Count < int64(homes[1]/8) {
			t.Errorf("%d reads for %d Homes though somebody came at every seventh", stmt.Count, homes[1])
		}
	}
}

// A page that asks what somebody likes is itself one that is waited for. It doesn't wait
// until nobody waits.
func TestAPageDoesNotWaitForItself(t *testing.T) {
	for name, ask := range map[string]func(context.Context, *Engine) error{
		"taste": func(ctx context.Context, e *Engine) error {
			_, _, err := e.buildTaste(ctx, core.User{ID: 7})
			return err
		},
		"report": func(ctx context.Context, e *Engine) error {
			_, err := e.RecommendationReport(ctx, 30, 0)
			return err
		},
		"report on a kind": func(ctx context.Context, e *Engine) error {
			_, err := e.RecommendationDetail(ctx, 30, KindBecause, 0)
			return err
		},
		"rows": func(ctx context.Context, e *Engine) error {
			_, err := e.RowInsights(ctx, 7)
			return err
		},
	} {
		h := newHarness(t, nil)
		showHomes(t, h.e.store, rand.New(rand.NewPCG(2, 2)), 7, 10, 5)
		ctx, cancel := context.WithCancel(t.Context())
		looks := 0
		forget := store.CountPeople(h.db, func() bool {
			if looks++; looks > 100 {
				cancel()
			}
			return true
		})
		if err := ask(ctx, h.e); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if looks == 0 {
			t.Errorf("%s: never looked whether somebody waits", name)
		}
		forget()
		cancel()
	}
}

// Nearly all Homes are often those of one viewer. The question of another one still reads
// only their own.
func TestAViewersHomesAreFoundBesideThoseOfABusyOne(t *testing.T) {
	t.Setenv(store.TestPostgresEnv, "")
	s, _, _ := openHomes(t)
	if _, err := s.db.Exec(`DELETE FROM personalize_home_impressions WHERE user_id=2; ANALYZE`); err != nil {
		t.Fatal(err)
	}
	rows, err := s.db.Query(`EXPLAIN QUERY PLAN `+homeTextsSQL, 9, 5, homesAtOnce)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	plan := ""
	for rows.Next() {
		var id, parent, unused int
		var step string
		if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
			t.Fatal(err)
		}
		plan += step + "\n"
	}
	if !strings.Contains(plan, "(user_id=? AND window_id>?)") || strings.Contains(plan, "TEMP B-TREE") {
		t.Errorf("reads them all:\n%s", plan)
	}
}
