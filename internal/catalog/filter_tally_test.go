package catalog

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sort"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// catalog_filter_tally and its series proofs must equal what the titles
// count, for the keys the online backfill has reached while it runs and for
// every key once it is done, through every kind of catalogue write and a
// fold. The facets read from it (content ratings, languages, tags, and every
// facet of a listing that hides series not aired yet) must equal the direct
// counts.
func TestFilterTallyMatchesLiveCounts(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	c, err := New(db, nil, config.Catalog{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	chunk := filterTallyChunk
	filterTallyChunk = 9
	t.Cleanup(func() { filterTallyChunk = chunk })
	rng := rand.New(rand.NewPCG(3, 5))
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// The availability component owns these tables; their schema as there.
	exec(`CREATE TABLE IF NOT EXISTS availability_releases(rating_key BIGINT NOT NULL, state TEXT NOT NULL, last_seen BIGINT NOT NULL DEFAULT 0)`)
	exec(`CREATE TABLE IF NOT EXISTS availability_hidden(kind TEXT NOT NULL,rating_key BIGINT NOT NULL,from_seq BIGINT NOT NULL,to_seq BIGINT NOT NULL,PRIMARY KEY(kind,rating_key,from_seq))`)

	ratings := []string{"", "G", "PG-13", "R", "TV-Y", "TV-14", "TV-MA"}
	released := func() int64 {
		switch rng.IntN(7) {
		case 0:
			return 0 // unknown
		case 1:
			return now.Add(time.Duration(1+rng.IntN(48)) * time.Hour).Unix() // coming
		case 2:
			return now.Add(-time.Duration(1+rng.IntN(20)) * time.Hour).Unix() // in the premiere window
		case 3:
			return now.Add(-time.Duration(rng.IntN(3000)) * time.Second).Unix() // the last hour
		default:
			return now.Add(-time.Duration(48+rng.IntN(20_000)) * time.Hour).Unix()
		}
	}
	lastAir := func() int64 {
		switch rng.IntN(5) {
		case 0, 1:
			return 0
		case 2:
			return now.Add(-30 * time.Minute).Unix()
		case 3:
			return now.Add(48 * time.Hour).Unix()
		default:
			return now.AddDate(-1, 0, 0).Unix()
		}
	}
	setValues := func(key core.RatingKey) {
		for _, j := range []struct {
			table, col string
			values     []string
		}{
			{"catalog_genres", "genre", []string{"Drama", "Comedy", "Kids", ""}},
			{"catalog_countries", "country", []string{"US", "GB", ""}},
			{"catalog_studios", "studio", []string{"Acme", "Banner", "Zeta", ""}},
			{"catalog_owner_tags", "tag", []string{"Owner Pick", "Rewatch", "Later", ""}},
		} {
			exec(`DELETE FROM `+j.table+` WHERE key=?`, int64(key))
			for _, v := range j.values {
				if rng.IntN(3) == 0 {
					exec(`INSERT INTO `+j.table+`(key,`+j.col+`) VALUES(?,?) ON CONFLICT DO NOTHING`, int64(key), v)
				}
			}
		}
	}
	insertTitle := func(key core.RatingKey, typ core.MediaType) {
		r := ratings[rng.IntN(len(ratings))]
		manual := ""
		if typ == core.TypeShow && rng.IntN(10) == 0 {
			manual = "show"
		}
		leaves := 0
		if rng.IntN(2) == 0 {
			leaves = 1 + rng.IntN(20)
		}
		exec(`INSERT INTO catalog_titles(key,type,title,sort_title,released_ts,browsable,adult,detail,content_rating,content_rating_rank,language,year,manual_type,last_air_ts,leaf_count)
			VALUES(?,?,?,?,?,?,?,1,?,?,?,?,?,?,?)`, int64(key), string(typ), fmt.Sprint("t", int64(key)),
			[]string{"alpha", "beta", "1st", "~x", "Zed", "mango"}[rng.IntN(6)]+fmt.Sprint(int64(key)), released(),
			flagInt(rng.IntN(6) > 0), flagInt(rng.IntN(12) == 0), r, int(contentrating.LevelOf(r)),
			[]string{"", "en", "fr", "ja"}[rng.IntN(4)], []int{0, 1994, 2019, 2026}[rng.IntN(4)], manual, lastAir(), leaves)
		setValues(key)
	}
	// A regular season or episode (season>0), or a special (season 0).
	insertChild := func(show int64, typ core.MediaType, season, episode int) {
		key := core.SeasonKey(show, season)
		if typ == core.TypeEpisode {
			key = core.EpisodeKey(show, season, episode)
		}
		exec(`INSERT INTO catalog_titles(key,type,title,sort_title,released_ts,browsable,adult,detail,show_key,season)
			VALUES(?,?,'c','c',?,1,?,1,?,?) ON CONFLICT DO NOTHING`, int64(key), string(typ), released(), flagInt(rng.IntN(8) == 0), int64(core.ShowKey(show)), season)
		if typ == core.TypeEpisode && rng.IntN(3) == 0 {
			exec(`INSERT INTO availability_releases(rating_key,state,last_seen) VALUES(?,'verified',?)`, int64(key), now.Unix())
		}
	}
	for i := int64(1); i <= 40; i++ {
		insertTitle(core.MovieKey(i), core.TypeMovie)
	}
	for i := int64(1); i <= 48; i++ {
		insertTitle(core.ShowKey(i), core.TypeShow)
		switch i % 4 {
		case 1:
			insertChild(i, core.TypeSeason, 1, 0)
			insertChild(i, core.TypeEpisode, 1, 1)
			insertChild(i, core.TypeEpisode, 1, 2)
		case 2:
			insertChild(i, core.TypeEpisode, 0, 1) // specials only
		case 3:
			insertChild(i, core.TypeEpisode, 2, 1)
		}
	}

	type tallyRow struct {
		typ, facet, value string
		rank, aired       int64
	}
	// What catalog_filter_tally and the series proofs hold for the titles
	// at or below upto, counted from the titles in Go.
	expected := func(upto int64) (map[tallyRow]int64, map[int64][2]int64) {
		t.Helper()
		proofs := map[int64][2]int64{}
		rows, err := db.QueryContext(ctx, `SELECT show_key, adult, release_known FROM catalog_titles WHERE type IN ('season','episode') AND season>0 AND show_key<>0`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var show, adult, known int64
			if err := rows.Scan(&show, &adult, &known); err != nil {
				t.Fatal(err)
			}
			p := proofs[show]
			if adult == 0 && known == 1 {
				p[0]++
			}
			p[1]++
			proofs[show] = p
		}
		rows.Close()
		values := map[string]map[int64][]string{}
		for _, j := range [][2]string{{"catalog_genres", "genre"}, {"catalog_countries", "country"}, {"catalog_studios", "studio"}, {"catalog_owner_tags", "tag"}} {
			values[j[1]] = map[int64][]string{}
			rows, err := db.QueryContext(ctx, `SELECT key, `+j[1]+` FROM `+j[0])
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var k int64
				var v string
				if err := rows.Scan(&k, &v); err != nil {
					t.Fatal(err)
				}
				if v != "" || j[1] == "tag" {
					values[j[1]][k] = append(values[j[1]][k], v)
				}
			}
			rows.Close()
		}
		want := map[tallyRow]int64{}
		rows, err = db.QueryContext(ctx, `SELECT key,type,content_rating,content_rating_rank,language,year,manual_type,last_air_ts,leaf_count,`+jumpBucketSQL("")+`
			FROM catalog_titles WHERE `+tallyMemberSQL("")+` AND key<=?`, upto)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var key, rank, year, air, leaves int64
			var typ, rating, language, manual, first string
			if err := rows.Scan(&key, &typ, &rating, &rank, &language, &year, &manual, &air, &leaves, &first); err != nil {
				t.Fatal(err)
			}
			p := proofs[key]
			var aired int64
			if typ != "show" || manual != "" || air != 0 || p[0] > 0 || (leaves > 0 && p[1] == 0) {
				aired = 1
			}
			add := func(facet, value string) { want[tallyRow{typ, facet, value, rank, aired}]++ }
			if rating != "" {
				add("rating", rating)
			}
			if language != "" {
				add("language", language)
			}
			for _, tag := range values["tag"][key] {
				add("tag", tag)
			}
			if typ == "show" && aired == 0 {
				for _, facet := range []string{"genre", "country", "studio"} {
					for _, v := range values[facet][key] {
						add(facet, v)
					}
				}
				if year > 0 {
					add("year", fmt.Sprint(year))
				}
				add("first", first)
			}
		}
		rows.Close()
		for show := range proofs {
			if show > upto {
				delete(proofs, show)
			}
		}
		return want, proofs
	}
	compare := func(stage string) {
		t.Helper()
		var upto, done int64
		if err := db.QueryRowContext(ctx, `SELECT upto, done FROM catalog_filter_tally_progress WHERE id=1`).Scan(&upto, &done); err != nil {
			t.Fatal(err)
		}
		if done == 1 {
			upto = 1<<63 - 1
		}
		want, wantProofs := expected(upto)
		have := map[tallyRow]int64{}
		rows, err := db.QueryContext(ctx, `SELECT type,facet,value,rating_rank,aired,SUM(n) FROM (
			SELECT type,facet,value,rating_rank,aired,n FROM catalog_filter_tally
			UNION ALL SELECT type,facet,value,rating_rank,aired,d FROM catalog_filter_tally_delta) x
			GROUP BY type,facet,value,rating_rank,aired HAVING SUM(n)<>0`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var r tallyRow
			var n int64
			if err := rows.Scan(&r.typ, &r.facet, &r.value, &r.rank, &r.aired, &n); err != nil {
				t.Fatal(err)
			}
			have[r] = n
		}
		rows.Close()
		for r, n := range want {
			if have[r] != n {
				t.Errorf("%s (upto %d, done %d): %+v kept %d, titles %d", stage, upto, done, r, have[r], n)
			}
		}
		for r, n := range have {
			if _, ok := want[r]; !ok {
				t.Errorf("%s (upto %d, done %d): %+v kept %d, titles none", stage, upto, done, r, n)
			}
		}
		haveProofs := map[int64][2]int64{}
		rows, err = db.QueryContext(ctx, `SELECT show_key, witnesses, children FROM catalog_show_air_proof WHERE witnesses<>0 OR children<>0`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var show int64
			var p [2]int64
			if err := rows.Scan(&show, &p[0], &p[1]); err != nil {
				t.Fatal(err)
			}
			haveProofs[show] = p
		}
		rows.Close()
		if fmt.Sprint(haveProofs) != fmt.Sprint(wantProofs) {
			t.Errorf("%s (upto %d, done %d): proofs kept %v, titles %v", stage, upto, done, haveProofs, wantProofs)
		}
	}
	step := filterTallyStep(store.DialectOf(db))
	steps := func(n int) {
		t.Helper()
		for range n {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := step(ctx, tx); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Every kind of write: title columns one and many rows at a time, the
	// join tables, series children appearing, vanishing and changing their
	// witness, titles arriving and leaving.
	round := 0
	writes := func() {
		t.Helper()
		round++
		for i := int64(1); i <= 48; i++ {
			show := core.ShowKey(i)
			switch (i + int64(round)) % 9 {
			case 0:
				exec(`UPDATE catalog_titles SET last_air_ts=? WHERE key=?`, lastAir(), int64(show))
			case 1:
				exec(`INSERT INTO catalog_titles(key,type,title,sort_title,released_ts,browsable,adult,detail,show_key,season)
					SELECT ?+n,'episode','e','e',?,1,0,1,?,3 FROM (SELECT 1 AS n UNION ALL SELECT 2 UNION ALL SELECT 3) x WHERE true ON CONFLICT DO NOTHING`,
					int64(core.EpisodeKey(i, 3, 0)), released(), int64(show))
			case 2:
				exec(`DELETE FROM catalog_titles WHERE show_key=? AND type IN ('season','episode')`, int64(show))
			case 3:
				exec(`UPDATE catalog_titles SET adult=1-adult WHERE show_key=? AND type='episode'`, int64(show))
			case 4:
				exec(`UPDATE catalog_titles SET released_ts=? WHERE show_key=?`, released(), int64(show))
			case 5:
				setValues(show)
			case 6:
				r := ratings[rng.IntN(len(ratings))]
				exec(`UPDATE catalog_titles SET content_rating=?, content_rating_rank=?, language=?, year=year+1, sort_title=? WHERE key=?`,
					r, int(contentrating.LevelOf(r)), []string{"", "en", "de"}[rng.IntN(3)], fmt.Sprint("re", i), int64(show))
			case 7:
				exec(`UPDATE catalog_titles SET browsable=1-browsable, manual_type=CASE WHEN manual_type='' THEN 'show' ELSE '' END WHERE key=?`, int64(show))
			case 8:
				exec(`UPDATE catalog_titles SET season=0 WHERE show_key=? AND type='episode'`, int64(show))
			}
		}
		exec(`UPDATE catalog_titles SET leaf_count=CASE WHEN leaf_count=0 THEN 4 ELSE 0 END WHERE type='show' AND key%3=?`, round%3)
		exec(`UPDATE catalog_owner_tags SET tag='Owner Pick' WHERE tag='Later' AND NOT EXISTS (SELECT 1 FROM catalog_owner_tags o WHERE o.key=catalog_owner_tags.key AND o.tag='Owner Pick')`)
		exec(`UPDATE catalog_genres SET genre='Drama' WHERE genre='Comedy' AND NOT EXISTS (SELECT 1 FROM catalog_genres d WHERE d.key=catalog_genres.key AND d.genre='Drama')`)
		exec(`DELETE FROM catalog_studios WHERE studio='Zeta'`)
		exec(`DELETE FROM catalog_titles WHERE key IN (?,?)`, int64(core.ShowKey(int64(round*5))), int64(core.MovieKey(int64(round*7))))
		for i := range 3 {
			id := int64(100 + round*10 + i)
			insertTitle(core.ShowKey(id), core.TypeShow)
			if i > 0 {
				insertChild(id, core.TypeEpisode, 1, 1)
			}
			insertTitle(core.MovieKey(id), core.TypeMovie)
		}
		exec(`UPDATE catalog_titles SET content_rating='PG-13', content_rating_rank=? WHERE type='movie' AND key%4=?`, int(contentrating.LevelOf("PG-13")), round%4)
	}

	// The migration ran on an empty catalogue: the triggers count it all.
	compare("triggers")
	writes()
	compare("triggers after writes")

	// A tier swap (or an upgrade over a populated catalogue) starts the
	// online backfill over. Until it finishes, reads take the live count.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := resetFilterTally(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	c.restartFilterTally()
	compare("reset")
	gated := core.Filter{Type: core.TypeShow, GateShowAired: true, ShowGateCutoff: now.Add(-24 * time.Hour).Unix(), GateNow: now.Unix()}
	if _, ok := c.facetTallyShape(ctx, gated); ok {
		t.Fatal("a listing hiding unaired series read the tally before the backfill finished")
	}
	steps(3)
	compare("mid-backfill")
	writes()
	compare("mid-backfill after writes")
	steps(4)
	writes()
	compare("mid-backfill after more writes")
	if _, err := c.foldLibraryTallies(ctx); err != nil {
		t.Fatal(err)
	}
	compare("mid-backfill after a fold")

	if err := store.DrainOnlineWork(ctx, db); err != nil {
		t.Fatal(err)
	}
	compare("backfilled")
	writes()
	compare("backfilled after writes")
	if _, err := c.foldLibraryTallies(ctx); err != nil {
		t.Fatal(err)
	}
	compare("backfilled after a fold")
	c.filterTally.recheck.Store(0)
	if _, ok := c.facetTallyShape(ctx, gated); !ok {
		t.Fatal("a listing hiding unaired series does not read the finished tally")
	}

	// The facets from the tallies are the direct counts, in the same order,
	// with and without the unaired series, for an unrestricted and a
	// restricted viewer.
	excluded := []core.RatingKey{core.ShowKey(3), core.ShowKey(9), core.MovieKey(4)}
	cutoff := now.Add(-24 * time.Hour).Unix()
	filters := []core.Filter{
		{Type: core.TypeShow},
		{Type: core.TypeMovie},
		{},
		gated,
		{GateShowAired: true, ShowGateCutoff: cutoff, GateNow: now.Unix()},
		{Type: core.TypeShow, GateShowAired: true, ShowGateCutoff: cutoff, GateNow: now.Add(-2 * time.Hour).Unix()},
		{Type: core.TypeShow, GateShowAired: true, ShowGateCutoff: cutoff, GateNow: now.Unix(), MaxContentRating: "TV-14", ExcludeKeys: excluded, CatalogViewerID: 5},
		{Type: core.TypeShow, GateShowAired: true, ShowGateCutoff: cutoff, GateNow: now.Unix(), HiddenShowSeq: 7},
		{Type: core.TypeShow, MaxContentRating: "TV-14", ExcludeKeys: excluded},
	}
	exec(`INSERT INTO availability_hidden(kind,rating_key,from_seq,to_seq) VALUES('show',?,1,9223372036854775807)`, int64(core.ShowKey(12)))
	facets := make([]string, 0, len(tallyFacets))
	for facet := range tallyFacets {
		facets = append(facets, facet)
	}
	sort.Strings(facets)
	read := func(stage string) {
		t.Helper()
		tallied := map[string]int{}
		for fi, f := range filters {
			ff := c.viewerPaging(ctx, f)
			where, args, err := c.browseWhere(ff)
			if err != nil {
				t.Fatal(err)
			}
			for _, facet := range facets {
				got, ok, err := c.facetFromTally(ctx, ff, facet, where, args)
				if err != nil {
					t.Fatalf("%s filter %d: %s: %v", stage, fi, facet, err)
				}
				if !ok {
					continue
				}
				if ff.GateShowAired {
					tallied[facet]++
				}
				q, err := c.facetCountSQL(facet, where)
				if err != nil {
					t.Fatal(err)
				}
				rows, err := db.QueryContext(ctx, q, args...)
				if err != nil {
					t.Fatal(err)
				}
				var want []string
				for rows.Next() {
					var k string
					var n int
					if err := rows.Scan(&k, &n); err != nil {
						t.Fatal(err)
					}
					want = append(want, fmt.Sprint(k, "=", n))
				}
				rows.Close()
				var have []string
				for _, v := range got {
					have = append(have, fmt.Sprint(v.Key, "=", v.Count))
				}
				if fmt.Sprint(have) != fmt.Sprint(want) {
					t.Errorf("%s filter %d: %s from the tally %v, titles %v", stage, fi, facet, have, want)
				}
			}
		}
		for _, facet := range []string{"contentRating", "tag", "language", "genre", "studio", "year", "firstCharacter"} {
			if tallied[facet] == 0 {
				t.Errorf("%s: %s never came from the tally for a listing hiding unaired series", stage, facet)
			}
		}
	}
	read("backfilled")
	writes()
	read("after writes")
	// Series premiere, air and settle as the clock moves.
	now = now.Add(30 * time.Hour)
	for i := range filters {
		if filters[i].GateShowAired {
			filters[i].ShowGateCutoff = now.Add(-24 * time.Hour).Unix()
			filters[i].GateNow = now.Unix()
		}
	}
	read("a day later")
	if _, err := c.foldLibraryTallies(ctx); err != nil {
		t.Fatal(err)
	}
	read("after a fold")
	if err := RebuildLibraryCounts(ctx, db); err != nil {
		t.Fatal(err)
	}
	compare("after a rebuild")
	read("after a rebuild")
}
