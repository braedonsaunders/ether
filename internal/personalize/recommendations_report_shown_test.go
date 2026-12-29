package personalize

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The owner's report counts the rows and titles that asking the database for every single
// one gives: with rows that led to a play, and with what an earlier version has counted.
func TestReportCountsWhatWasShown(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	s := &sqlStore{db: db, loc: time.UTC}
	random := rand.New(rand.NewPCG(11, 4))
	for viewer := range int64(4) {
		showHomes(t, s, random, viewer+1, 50, 9)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	read := func(query string, args ...any) map[string]int {
		t.Helper()
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]int{}
		for rows.Next() {
			values, into := make([]string, len(columns)), make([]any, len(columns))
			for i := range values {
				into[i] = &values[i]
			}
			if err := rows.Scan(into...); err != nil {
				t.Fatal(err)
			}
			out[strings.Join(values, "|")]++
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	hubs := []string{"home.hiddengems", "movie.top10", "tv.because.4", "home.gone"}
	kinds := []string{KindHiddenGems, KindTop10, KindBecause}
	for i := range 60 {
		day, viewer, hub, app := dayOf(testNow.AddDate(0, 0, -random.IntN(9)), s.loc), 1+random.IntN(5), hubs[random.IntN(4)], []string{"plex", "jellyfin"}[random.IntN(2)]
		kind, key := kinds[random.IntN(3)], int64(movieKey(0, random.IntN(40)))
		switch i % 3 {
		case 0:
			exec(`INSERT INTO personalize_recommendation_days(day,user_id,hub_id,app,kind,title,position,first_at,play_id,completed,watched_ms) VALUES(?,?,?,?,?,?,?,1,?,?,?) ON CONFLICT DO NOTHING`,
				day, viewer, hub, app, kind, "A "+kind, random.IntN(4), random.IntN(4)-1, random.IntN(2), random.IntN(5000))
		case 1:
			exec(`INSERT INTO personalize_recommendation_titles(kind,day,user_id,item_key,impressions,plays) VALUES(?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
				kind, day, viewer, key, random.IntN(3), random.IntN(2))
		default:
			exec(`INSERT INTO personalize_recommendation_entries(day,user_id,hub_id,app,item_key,last_at,rank) VALUES(?,?,?,?,?,1,1) ON CONFLICT DO NOTHING`, day, viewer, hub, app, key)
		}
	}
	from, to := dayOf(testNow.AddDate(0, 0, -6), s.loc), dayOf(testNow, s.loc)
	for _, viewer := range []int64{0, 2, 5, 77} {
		where, args := ` WHERE day BETWEEN ? AND ?`, []any{from, to}
		if viewer > 0 {
			where, args = where+` AND user_id=?`, append(args, viewer)
		}
		want := read(`SELECT day,user_id,hub_id,app,kind,title,position,play_id,completed,watched_ms FROM personalize_report_cohorts`+where, args...)
		for _, kind := range append(kinds, "", "nothing") {
			rows, titles, err := s.shownRows(ctx, from, to, viewer, kind)
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]int{}
			for _, r := range rows {
				got[fmt.Sprintf("%d|%d|%s|%s|%s|%s|%d|%d|%d|%d", r.day, r.user, r.hub, r.app, r.kind, r.title, r.position, r.play, r.completed, r.watched)]++
			}
			if !maps.Equal(got, want) {
				t.Errorf("viewer %d: %d rows, want %d", viewer, len(got), len(want))
			}
			if kind == "" {
				continue
			}
			counted := map[string]int{}
			for key, n := range titles {
				counted[fmt.Sprintf("%d|%d|%d", key, n.impressions, n.plays)]++
			}
			if want := read(`SELECT item_key,CAST(SUM(impressions) AS BIGINT),CAST(SUM(plays) AS BIGINT) FROM personalize_report_titles`+where+` AND kind=? GROUP BY item_key`,
				append(args[:len(args):len(args)], kind)...); !maps.Equal(counted, want) {
				t.Errorf("viewer %d, %s: titles %v, want %v", viewer, kind, counted, want)
			}
		}
	}
	// The groups and their order.
	e := &Engine{store: s, loc: s.loc, opts: Options{Now: func() time.Time { return testNow }}}
	detail, err := e.RecommendationDetail(ctx, 7, KindBecause, 0)
	if err != nil {
		t.Fatal(err)
	}
	for field, groups := range map[string][]core.RecommendationGroup{"position": detail.Positions, "user_id": detail.Viewers, "app": detail.Apps} {
		got := map[string]int{}
		for i, g := range groups {
			got[fmt.Sprintf("%s|%d|%d|%d|%d|%d", g.Key, g.Impressions, g.Plays, g.Measured, g.Completed, g.WatchedMS)]++
			if i > 0 && field != "position" && (g.Plays > groups[i-1].Plays || g.Plays == groups[i-1].Plays && g.Impressions > groups[i-1].Impressions) {
				t.Errorf("%s: %v after %v", field, g, groups[i-1])
			}
		}
		want := read(`SELECT `+field+`,COUNT(*),COUNT(CASE WHEN play_id<>0 THEN 1 END),COUNT(CASE WHEN play_id>0 THEN 1 END),CAST(SUM(completed) AS BIGINT),CAST(SUM(watched_ms) AS BIGINT)
			FROM personalize_report_cohorts WHERE day BETWEEN ? AND ? AND kind=? AND (?<>'position' OR position>0) GROUP BY `+field, from, to, KindBecause, field)
		if len(got) == 0 || !maps.Equal(got, want) {
			t.Errorf("%s: %v, want %v", field, got, want)
		}
	}
	if len(detail.Top) == 0 || len(detail.Unplayed) == 0 {
		t.Errorf("titles %v and %v", detail.Top, detail.Unplayed)
	}
}
