package personalize

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// What the ranker learns from is what asking for every single title that was shown gives:
// how often each was shown and played, the outcomes, the newest examples and their order,
// and the titles a play can have come from.
func TestRankerLearnsFromWhatWasShown(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	random := rand.New(rand.NewPCG(6, 6))
	now := time.Now().Truncate(time.Second)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	features := func() []byte {
		raw := make([]float32, numRaw)
		for i := range raw {
			raw[i] = float32(random.IntN(100))
		}
		return encodeFeatures(raw)
	}
	for id := range int64(30) {
		exec(`INSERT INTO personalize_plays(id,user_id,item_key,taste_key,started_at,updated_at,completed,abandoned,max_fraction) VALUES(?,1,1,1,?,1,?,?,?)`,
			id+1, ms(now.Add(-time.Duration(id)*time.Hour)), random.IntN(2), random.IntN(3)/2, random.Float64())
	}
	kinds := []string{KindHiddenGems, KindTop10, KindBecause}
	apps := []string{"plex", "jellyfin"}
	labels := []int{labelPending, labelNegative, labelPlayed, labelSuperseded}
	for i := range 200 {
		viewer, at := int64(1+random.IntN(4)), now.Add(-time.Duration(random.Int64N(int64(65*24*time.Hour)))).Add(-time.Minute)
		if i%3 == 0 {
			at = now.Add(-time.Duration(random.Int64N(int64(50 * time.Hour)))).Add(-time.Minute)
		}
		if i%4 == 0 { // in the serve log
			exec(`INSERT INTO personalize_serves(id,user_id,first_at,last_at,surface,app,session_id) VALUES(?,?,?,?,'home',?,'s')`, i+1, viewer, ms(at), ms(at)+random.Int64N(5000), apps[random.IntN(2)])
			for item := range 4 {
				key, label, play := movieKey(0, random.IntN(12)), labels[random.IntN(4)], int64(0)
				if label == labelPlayed {
					play = 1 + random.Int64N(33)
				}
				exec(`INSERT INTO personalize_serve_items(serve_id,user_id,item_key,taste_key,hub_id,kind,row_pos,item_pos,baseline,fv,features,label,play_id,play_started_at) VALUES(?,?,?,?,'home.x',?,0,?,0.5,?,?,?,?,?)`,
					i+1, viewer, int64(key), int64(key), kinds[random.IntN(3)], item, rawFeatureVersion, features(), label, play, random.Int64N(2)*ms(at))
			}
			continue
		}
		window := at.UnixNano() / int64(homeImpressionWindow)
		var rows []homeObservation
		for position, kind := range kinds {
			o := homeObservation{Day: dayOf(at, time.UTC), At: ms(at) - random.Int64N(3000), App: apps[random.IntN(2)], Session: "s", Hub: "home." + kind, Kind: kind, Surface: "home", Position: position}
			for item := range 5 {
				key := movieKey(0, random.IntN(12))
				o.Keys = append(o.Keys, key)
				if random.IntN(3) == 0 {
					continue
				}
				f := homeRankItem{key, key, item, rawFeatureVersion, ms(at.Add(featuresKept)), random.Float32(), features()}
				if random.IntN(12) == 0 {
					f.Version, f.Features = 77, []byte{1}
				}
				o.Features = append(o.Features, f)
			}
			rows = append(rows, o)
		}
		payload, err := json.Marshal(rows)
		if err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO personalize_home_impressions(user_id,window_id,observed_at,payload) VALUES(?,?,?,?) ON CONFLICT DO NOTHING`, viewer, window, ms(at), string(payload))
		for n := range 4 {
			label, play := labels[1+random.IntN(3)], int64(0)
			if label == labelPlayed {
				play = 1 + random.Int64N(33) // some are gone
			}
			exec(`INSERT INTO personalize_home_rank_labels(user_id,window_id,observation,item_pos,label,play_id,play_started_at) VALUES(?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
				viewer, window, random.IntN(3), n, label, play, ms(at)+int64(n))
		}
	}
	list := func(query string, args ...any) (out []string) {
		t.Helper()
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		columns, _ := rows.Columns()
		for rows.Next() {
			values, into := make([]any, len(columns)), make([]any, len(columns))
			for i := range values {
				into[i] = &values[i]
			}
			if err := rows.Scan(into...); err != nil {
				t.Fatal(err)
			}
			out = append(out, fmt.Sprint(values...))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	same := func(what string, got, want []string) {
		t.Helper()
		if len(want) == 0 || !slices.Equal(got, want) {
			t.Errorf("%s: %d %v\nwant %d %v", what, len(got), got[:min(len(got), 5)], len(want), want[:min(len(want), 5)])
		}
	}
	for _, back := range []time.Duration{30 * 24 * time.Hour, 60 * time.Hour} {
		since := now.Add(-back)
		viewers, rates, err := loadExposure(ctx, db, since)
		if err != nil {
			t.Fatal(err)
		}
		var serves, titles, played []string
		for _, id := range slices.Sorted(maps.Keys(viewers)) {
			if viewers[id].serves > 0 {
				serves = append(serves, fmt.Sprint(id, int64(viewers[id].serves)))
			}
			for _, key := range slices.Sorted(maps.Keys(viewers[id].items)) {
				x := viewers[id].items[key]
				titles = append(titles, fmt.Sprint(id, int64(key), int64(x.n), ms(x.last)))
			}
		}
		same("pages", serves, list(`SELECT user_id,COUNT(*) FROM (SELECT user_id,last_at FROM personalize_serves
			UNION ALL SELECT user_id,MAX(last_at) FROM personalize_home_rank_items GROUP BY user_id,serve_id) s WHERE last_at>=? GROUP BY user_id ORDER BY user_id`, ms(since)))
		same("titles", titles, list(`SELECT user_id,item_key,COUNT(*),MAX(last_at) FROM personalize_rank_samples WHERE last_at>=? GROUP BY user_id,item_key ORDER BY user_id,item_key`, ms(since)))
		for _, key := range slices.Sorted(maps.Keys(rates)) {
			played = append(played, fmt.Sprintf("%d %.9f", int64(key), rates[key]))
		}
		var want []string
		rows, err := db.QueryContext(ctx, `SELECT taste_key,COUNT(*),SUM(CASE WHEN label=1 THEN 1 ELSE 0 END) FROM personalize_rank_samples WHERE last_at>=? AND label IN (0,1) GROUP BY taste_key ORDER BY taste_key`, ms(since))
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var key int64
			var n, plays float64
			if err := rows.Scan(&key, &n, &plays); err != nil {
				t.Fatal(err)
			}
			want = append(want, fmt.Sprintf("%d %.9f", key, smoothedRate(plays, n)))
		}
		rows.Close()
		same("rates", played, want)
	}
	outcomes, err := readRankOutcomes(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	same("outcomes", []string{fmt.Sprint(outcomes.revision, int64(outcomes.labels))}, list(`SELECT revision+packed.labels+packed.rewards,o.labels+packed.labels
		FROM personalize_ranker_outcomes o CROSS JOIN (SELECT COUNT(*) AS labels,CAST(COALESCE(SUM(CASE WHEN i.label=1 AND p.id IS NOT NULL THEN
			1+COALESCE(p.completed,0)*2+COALESCE(p.abandoned,0)*4+CASE WHEN p.max_fraction>=0.5 THEN 8 ELSE 0 END ELSE 0 END),0) AS BIGINT) AS rewards
			FROM personalize_rank_samples i LEFT JOIN personalize_plays p ON p.id=i.play_id WHERE i.serve_id<0 AND i.label IN (0,1)) packed WHERE o.id=1`))
	for _, limit := range []int{1, 60, 300, 100_000} {
		examples, total, err := loadExamples(ctx, db, limit)
		if err != nil {
			t.Fatal(err)
		}
		var got, want []string
		for _, x := range slices.Backward(examples) {
			got = append(got, fmt.Sprintf("%d %d %s %d %d %.4f %.2f", ms(x.at), x.user, x.kind, x.rowPos, x.itemPos, x.baseline, x.y))
		}
		rows, err := db.QueryContext(ctx, `SELECT i.first_at,i.user_id,i.kind,i.row_pos,i.item_pos,i.baseline,i.fv,i.label,COALESCE(p.completed,0),COALESCE(p.abandoned,0),COALESCE(p.max_fraction,0),p.id IS NOT NULL
			FROM personalize_rank_samples i LEFT JOIN personalize_plays p ON p.id=i.play_id AND i.label=1 WHERE i.label IN (0,1)
			ORDER BY i.first_at DESC,i.serve_id DESC,i.user_id,i.observation,i.row_pos,i.item_pos LIMIT ?`, limit)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for rows.Next() {
			var at, user int64
			var kind string
			var row, item, fv, label, completed, abandoned int
			var baseline, fraction, y float64
			var known bool
			if err := rows.Scan(&at, &user, &kind, &row, &item, &baseline, &fv, &label, &completed, &abandoned, &fraction, &known); err != nil {
				t.Fatal(err)
			}
			if n++; fv != rawFeatureVersion {
				continue
			}
			if label == labelPlayed {
				y = 0.6
				if known {
					y = playRecord{completed: completed != 0, abandoned: abandoned != 0, maxFraction: fraction}.reward()
				}
			}
			want = append(want, fmt.Sprintf("%d %d %s %d %d %.4f %.2f", at, user, kind, row, item, baseline, y))
		}
		rows.Close()
		if total != n {
			t.Errorf("%d of the newest %d read, want %d", total, limit, n)
		}
		if limit > 1 {
			same(fmt.Sprintf("the newest %d examples", limit), got, want)
		}
	}
	candidates := 0
	for i := range 12 {
		for viewer := range int64(4) {
			for _, match := range []recommendationMatch{{}, {recommendationCohort: recommendationCohort{hub: "home.x", app: "plex"}}} {
				key, to := movieKey(0, i), now.Add(-time.Duration(random.IntN(20))*time.Hour)
				from := to.Add(-attributionWindow)
				got, err := labelCandidates(ctx, db, viewer+1, key, from, to, 99, match)
				if err != nil {
					t.Fatal(err)
				}
				var have []string
				for _, c := range got {
					have = append(have, fmt.Sprint(c.serve, c.observation, int64(c.row), int64(c.item), c.first, c.last, c.key))
				}
				slices.Sort(have)
				all := `FROM personalize_rank_samples i LEFT JOIN personalize_plays p ON p.id=i.play_id WHERE i.user_id=? AND i.taste_key=? AND i.last_at>=? AND i.first_at<=? AND i.label IN (-1,0,1) AND (?='' OR i.app=?)`
				args := []any{viewer + 1, int64(key), ms(from), ms(to), match.app, match.app}
				var last int64
				if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(COALESCE(NULLIF(i.play_started_at,0),p.started_at,i.first_at)),0) `+all+` AND i.label=1`, args...).Scan(&last); err != nil {
					t.Fatal(err)
				}
				want := list(`SELECT i.serve_id,i.observation,i.row_pos,i.item_pos,i.first_at,i.last_at,i.item_key `+all+` AND i.label<>1 AND i.first_at>?`, append(args, last)...)
				slices.Sort(want)
				if !slices.Equal(have, want) {
					t.Errorf("viewer %d, title %d for %q: %v, want %v", viewer+1, i, match.app, have, want)
				}
				candidates += len(have)
			}
		}
	}
	if candidates == 0 {
		t.Error("no play could have come from what was shown")
	}
	// Taking features away begins with the oldest, and only goes as far as it must.
	count := func() (n int) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM personalize_serve_items)+(SELECT COUNT(*) FROM personalize_home_rank_items)`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := count()
	oldest := list(`SELECT user_id,serve_id FROM personalize_home_rank_items GROUP BY user_id,serve_id ORDER BY MIN(first_at),user_id LIMIT 3`)
	keys := list(`SELECT COUNT(*) FROM personalize_home_items`)
	removed, err := pruneHomeRankFeatures(ctx, db, before-20)
	if err != nil {
		t.Fatal(err)
	}
	if after := count(); after > before-20 || after < before-20-15 || int64(before-after) != removed {
		t.Errorf("%d features, then %d, %d said to be taken away", before, after, removed)
	}
	for _, home := range oldest[:1] {
		if left := list(`SELECT user_id,serve_id FROM personalize_home_rank_items GROUP BY user_id,serve_id ORDER BY MIN(first_at),user_id LIMIT 3`); slices.Contains(left, home) {
			t.Errorf("the oldest Home %s keeps its features", home)
		}
	}
	if now := list(`SELECT COUNT(*) FROM personalize_home_items`); !slices.Equal(now, keys) {
		t.Errorf("what was shown changed from %v to %v", keys, now)
	}
}

// None of the counts over weeks takes the texts apart in the database, where each is read
// again for every title in it.
func TestCountsOverWeeksLeaveTheTextsWhole(t *testing.T) {
	db := store.OpenTest(t)
	s := &sqlStore{db: db, loc: time.UTC}
	showHomes(t, s, rand.New(rand.NewPCG(1, 1)), 1, 5, 5)
	since := time.Now().AddDate(0, 0, -30)
	for name, count := range map[string]func(context.Context) error{
		"exposure": func(ctx context.Context) error { _, _, err := loadExposure(ctx, db, since); return err },
		"outcomes": func(ctx context.Context) error { _, err := readRankOutcomes(ctx, db); return err },
		"examples": func(ctx context.Context) error { _, _, err := loadExamples(ctx, db, 100); return err },
		"tidying":  func(ctx context.Context) error { _, err := pruneHomeRankFeatures(ctx, db, 100); return err },
		"label": func(ctx context.Context) error {
			_, err := labelCandidates(ctx, db, 1, movieKey(0, 1), since, time.Now(), 1, recommendationMatch{})
			return err
		},
		"report": func(ctx context.Context) error {
			_, _, err := s.shownRows(ctx, 20260101, 20991231, 0, KindBecause)
			return err
		},
	} {
		ctx, stats := store.WithQueryStats(t.Context())
		stats.TrackAllStatements()
		if err := count(ctx); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		for _, stmt := range stats.Statements() {
			for _, view := range []string{"personalize_home_rows", "personalize_home_items", "personalize_home_cohorts", "personalize_home_rank_items",
				"personalize_rank_samples", "personalize_report_cohorts", "personalize_report_titles"} {
				if strings.Contains(stmt.SQL, view) {
					t.Errorf("%s asks %s: %s", name, view, stmt.SQL)
				}
			}
		}
	}
}
