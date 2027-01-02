package catalog

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The total of a common word comes from what is in memory and the exceptions, or
// from one reading of all titles for a viewer with limits. It is the number that
// asking about each title found gives, whatever the release rules, the libraries
// and the clock, and it is the number of titles that the pages show.
func TestTotalIsWhatThePagesShow(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("PostgreSQL counts")
	}
	ctx := t.Context()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	rng := rand.New(rand.NewPCG(5, 17))
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := c.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	released := func() time.Time {
		switch rng.IntN(8) {
		case 0:
			return time.Time{}
		case 1:
			return now.Add(time.Duration(rng.IntN(48)) * time.Hour)
		case 2:
			return now.Add(-time.Duration(rng.IntN(3600)) * time.Second)
		case 3:
			return time.Unix(int64(-rng.IntN(1_000_000_000)), 0)
		case 4:
			return time.Unix(0, 0)
		}
		return now.Add(-time.Duration(rng.IntN(20_000)) * time.Hour)
	}
	names := []string{"The", "The Pine %d", "Behind the Pine %d", "Theatre %d", "Pine %d"}
	var titles []core.Title
	for i := range 300 {
		title := core.Title{Key: core.MovieKey(int64(i + 1)), Type: core.TypeMovie, Title: names[rng.IntN(len(names))], Released: released(),
			Popularity: float64(rng.IntN(90)), ContentRating: []string{"PG", "R", ""}[i%3]}
		if i%7 == 0 {
			title.Genres = []string{"Horror"}
		}
		if title.Title != "The" {
			title.Title = fmt.Sprintf(title.Title, i)
		}
		switch {
		case i%3 == 1:
			title.Key, title.Type = core.ShowKey(int64(i+1)), core.TypeShow
		case i%10 == 0:
			title.CollectionID, title.CollectionName = int64(60+i%20), "The Collection"
		case i%11 == 0:
			title.Cast = []core.Person{{Name: "The Pianist", TMDB: 77}}
		}
		titles = append(titles, title)
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	exec(`CREATE TABLE IF NOT EXISTS availability_hidden(kind TEXT NOT NULL,rating_key BIGINT NOT NULL,from_seq BIGINT NOT NULL,to_seq BIGINT NOT NULL,PRIMARY KEY(kind,rating_key,from_seq))`)
	exec(`CREATE TABLE IF NOT EXISTS availability_releases(rating_key BIGINT NOT NULL, state TEXT NOT NULL)`)
	for i, title := range titles {
		kind := string(title.Type)
		if rng.IntN(5) == 0 {
			exec(`INSERT INTO availability_hidden(kind,rating_key,from_seq,to_seq) VALUES(?,?,1,9223372036854775807)`, kind, title.Key)
		}
		if rng.IntN(6) == 0 {
			exec(`INSERT INTO libraries_catalogue_members(source_id,key) VALUES('local:4',?)`, title.Key)
		}
		if rng.IntN(5) == 0 {
			exec(`UPDATE catalog_titles SET browsable=0 WHERE key=?`, title.Key)
		}
		if rng.IntN(9) == 0 {
			exec(`UPDATE catalog_titles SET manual_type=type,manual_library=? WHERE key=?`, rng.IntN(3), title.Key)
		}
		if rng.IntN(12) == 0 {
			exec(`UPDATE catalog_titles SET adult=1 WHERE key=?`, title.Key)
		}
		if i%40 == 7 {
			exec(`INSERT INTO catalog_identity_alias(old_key,canonical_key) VALUES(?,?)`, title.Key, titles[(i+3)%len(titles)].Key)
		}
		if title.Type == core.TypeShow {
			exec(`UPDATE catalog_titles SET last_air_ts=? WHERE key=?`, []int64{0, now.AddDate(0, -9, 0).Unix(), now.Add(30 * time.Minute).Unix()}[rng.IntN(3)], title.Key)
		}
	}
	if people, err := c.peopleSearchMatches(ctx, parseSearchQuery("the"), false); err != nil || len(people) == 0 {
		t.Fatalf("nobody in the credits answers the word: %v", err)
	}
	month := now.AddDate(0, 0, -30).Unix()
	movie, show := core.Filter{Type: core.TypeMovie}, core.Filter{Type: core.TypeShow}
	with := func(f core.Filter, change func(*core.Filter)) core.Filter { change(&f); return f }
	aired := func(f *core.Filter) { f.GateShowAired, f.ShowGateCutoff, f.GateNow = true, month, now.Unix() }
	hidden := func(f *core.Filter) { f.HiddenMovieSeq, f.HiddenShowSeq = 7, 7 }
	manual := func(f *core.Filter) { f.ManualLibraryID = 1 }
	local := func(f *core.Filter) { f.CatalogueSources = []string{"local:4"} }
	scopes := map[string][]core.Filter{
		"all":               {movie, show},
		"films":             {movie},
		"shows":             {show},
		"aired":             {movie, with(show, aired)},
		"hidden":            {with(movie, hidden), with(show, hidden)},
		"aired and hidden":  {with(movie, hidden), with(with(show, hidden), aired)},
		"library":           {with(movie, manual), with(with(show, manual), aired)},
		"and local files":   {with(movie, manual), with(with(show, manual), aired), with(movie, local), with(show, local)},
		"local files first": {with(movie, local), with(with(show, local), aired), movie, with(show, aired)},
		"no R":              {with(movie, func(f *core.Filter) { f.ExcludeContentRatings = []string{"R"} }), show},
		"to PG":             {with(movie, func(f *core.Filter) { f.MaxContentRating = "PG" }), with(show, func(f *core.Filter) { f.MaxContentRating = "PG" })},
		"excluded":          {with(movie, func(f *core.Filter) { f.ExcludeKeys = []core.RatingKey{1, titles[0].Key, titles[3].Key} }), show},
		"label":             {with(movie, func(f *core.Filter) { f.IncludeCollectionNames = []string{"The Collection"} }), show},
		"only local files":  {with(movie, local), with(show, local)},
	}
	configs := []config.Catalog{
		{},
		{ShowUpcomingMovies: true},
		{ReleaseMode: config.ModeDigital},
		{Exclusions: []core.LibraryExclusion{{MediaType: "mixed", Match: "all", Rules: []core.CollectionRule{{Field: "genre", Op: "in", Value: json.RawMessage(`["Horror"]`)}}}}},
	}
	live := []core.Title{
		{Key: core.MovieKey(9001), Type: core.TypeMovie, Title: "The Elsewhere", Released: now.AddDate(-1, 0, 0)},
		{Key: titles[0].Key, Type: core.TypeMovie, Title: "The", Released: now.AddDate(-1, 0, 0)},
		{Key: titles[2].Key, Type: core.TypeMovie, Title: titles[2].Title, Released: now.AddDate(-1, 0, 0)},
	}
	used := map[string]int{}
	for _, clock := range []time.Duration{0, 2 * time.Hour, 24 * time.Hour} {
		at := now.Add(clock)
		c.SetNow(func() time.Time { return at })
		for ci, cfg := range configs {
			c.UpdateConfig(cfg)
			setTestPolicies(t, c, cfg.Exclusions, cfg.VisibilityDefault)
			for name, filters := range scopes {
				var types []core.MediaType
				for _, f := range filters {
					if !slices.Contains(types, f.Type) {
						types = append(types, f.Type)
					}
				}
				for _, query := range []string{"the", "a", "pin"} {
					for _, extra := range [][]core.Title{nil, live} {
						read := func(oneByOne int, each bool, offset int) core.CanonicalSearchPage {
							c.searchJudge = searchJudgeLimits{oneByOne: oneByOne, noExceptions: each}
							page, _, err := c.StoredRootSearchPage(core.WithSearchLocalOnly(ctx), query, types, filters, core.SearchPageOrder{}, offset, 40, nil, slices.Clone(extra), nil, nil)
							if err != nil {
								t.Fatal(err)
							}
							return page
						}
						want := read(math.MaxInt, true, 0)
						for way, limits := range map[string]searchJudgeLimits{"the exceptions": {oneByOne: math.MaxInt}, "every title": {oneByOne: 1, noExceptions: true}} {
							got := read(limits.oneByOne, limits.noExceptions, 0)
							if got.Total != want.Total || got.ExactTitlePrefix != want.ExactTitlePrefix || got.Named != want.Named {
								t.Errorf("%q, %s, config %d, %v later, %d live, by %s: %d titles, %d exact, named %t; counted %d, %d, %t", query, name, ci, clock, len(extra), way,
									got.Total, got.ExactTitlePrefix, got.Named, want.Total, want.ExactTitlePrefix, want.Named)
							}
							shown := map[core.RatingKey]bool{}
							for offset := 0; offset < got.Total; offset += 40 {
								for _, title := range read(limits.oneByOne, limits.noExceptions, offset).Items {
									if shown[title.Key] {
										t.Errorf("%q, %s, config %d by %s: %d is shown twice", query, name, ci, way, title.Key)
									}
									shown[title.Key] = true
								}
							}
							if len(shown) != got.Total {
								t.Errorf("%q, %s, config %d, %v later, %d live, by %s: the pages show %d titles, the total is %d", query, name, ci, clock, len(extra), way, len(shown), got.Total)
							}
						}
					}
				}
				if _, _, _, ok := c.searchExceptions(ctx, filters); ok {
					used[name]++
				}
			}
		}
	}
	for _, name := range []string{"all", "aired", "hidden", "aired and hidden", "library", "and local files", "local files first", "excluded"} {
		if used[name] == 0 {
			t.Errorf("%s was always counted", name)
		}
	}
	for _, name := range []string{"no R", "to PG", "label", "only local files"} {
		if used[name] != 0 {
			t.Errorf("%s was not counted", name)
		}
	}
}

// A viewer with limits finds the misspelt title they may see, also when what
// they typed is the name of ten titles that are hidden from them.
func TestMisspeltTitleIsFoundBehindHiddenOnes(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	titles := []core.Title{{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Frozen", Released: time.Unix(1_000_000_000, 0), Popularity: 40, VoteCount: 9000, ContentRating: "PG"}}
	for i := range 12 {
		titles = append(titles, core.Title{Key: core.MovieKey(int64(i + 2)), Type: core.TypeMovie, Title: "Frozn", Released: time.Unix(1_000_000_000, 0),
			Popularity: 90, VoteCount: 30_000, ContentRating: "R"})
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	find := func(query string, viewer *core.User, rating string) []core.Title {
		page, _, err := c.StoredRootSearchPage(core.WithSearchLocalOnly(core.WithCatalogViewer(ctx, viewer)), query, []core.MediaType{core.TypeMovie},
			[]core.Filter{{Type: core.TypeMovie, MaxContentRating: rating}}, core.SearchPageOrder{}, 0, 20, nil, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if page.Total != len(page.Items) {
			t.Fatalf("%q: %d titles, the total is %d", query, len(page.Items), page.Total)
		}
		return page.Items
	}
	if all := find("frozn", &core.User{ID: 1, IsOwner: true}, ""); len(all) != 12 {
		t.Fatalf("the owner finds %d titles", len(all))
	}
	child := &core.User{ID: 7, MaxContentRating: "PG"}
	if seen := find("frozn", child, "PG"); len(seen) != 1 || seen[0].Key != core.MovieKey(1) {
		t.Fatalf("the child finds %v", seen)
	}
	if seen := find("frozen", child, "PG"); len(seen) != 1 {
		t.Fatalf("the child finds %v", seen)
	}
}

// What a viewer may see is kept for a while, for the total. A page never rests on
// it alone: a title that another server has just taken from the viewer is not on
// it, although this server has not heard of it.
func TestKeptAnswerNeverShowsATitle(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	var titles []core.Title
	for i := range 60 {
		titles = append(titles, core.Title{Key: core.MovieKey(int64(i + 1)), Type: core.TypeMovie, Title: fmt.Sprintf("The Pine %d", i), Released: time.Unix(1_000_000_000, 0),
			Popularity: float64(90 - i), ContentRating: []string{"PG", "R"}[i%2]})
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS state_watch_listing(user_id BIGINT PRIMARY KEY, committed BIGINT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS watchlist_items_revision(user_id BIGINT PRIMARY KEY, generation BIGINT NOT NULL)`,
	} {
		if _, err := c.db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	c.searchJudge = searchJudgeLimits{oneByOne: 1, noExceptions: true}
	child := core.WithSearchLocalOnly(core.WithCatalogViewer(ctx, &core.User{ID: 7, MaxContentRating: "PG"}))
	filters := []core.Filter{{Type: core.TypeMovie, MaxContentRating: "PG"}}
	read := func(noTotal bool, offset int) core.CanonicalSearchPage {
		page, _, err := c.StoredRootSearchPage(child, "the pine", []core.MediaType{core.TypeMovie}, filters, core.SearchPageOrder{NoTotal: noTotal}, offset, 10, nil, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return page
	}
	if page := read(false, 0); page.Total != 30 || len(page.Items) != 10 || page.Items[0].Key != core.MovieKey(1) {
		t.Fatalf("the child finds %d titles, the first page has %d", page.Total, len(page.Items))
	}
	if len(c.viewerSets.sets) == 0 {
		t.Fatal("no answer was kept")
	}
	// Many searches while titles are written: one reading serves them.
	var searches sync.WaitGroup
	for range 20 {
		searches.Go(func() {
			c.writeGen.Add(1)
			// As a sync does: the revision of the rules moves with it.
			if _, err := c.db.ExecContext(ctx, `UPDATE catalog_titles SET released_ts=released_ts+1 WHERE key=?`, core.MovieKey(3)); err != nil {
				t.Error(err)
			}
			_ = read(false, 0)
		})
	}
	searches.Wait()
	if idle := c.BackgroundIdle(); idle != nil {
		<-idle
	}
	if c.viewerSets.begun != 1 || len(c.viewerSets.reading) != 0 {
		t.Fatalf("all titles were read %d times, %d readings go on", c.viewerSets.begun, len(c.viewerSets.reading))
	}
	var generation int64
	if err := c.db.QueryRowContext(ctx, `SELECT generation FROM viewer_policy_epoch WHERE id=1`).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `UPDATE catalog_titles SET content_rating='R',content_rating_rank=(SELECT content_rating_rank FROM catalog_titles WHERE key=?),
		enforcement_rating=(SELECT enforcement_rating FROM catalog_titles WHERE key=?) WHERE key IN (?,?)`, core.MovieKey(2), core.MovieKey(2), core.MovieKey(1), core.MovieKey(13)); err != nil {
		t.Fatal(err)
	}
	// As if nothing had told of it, the journal neither.
	if _, err := c.db.ExecContext(ctx, `UPDATE viewer_policy_epoch SET generation=? WHERE id=1`, generation); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `DELETE FROM catalog_title_changes WHERE key IN (?,?)`, core.MovieKey(1), core.MovieKey(13)); err != nil {
		t.Fatal(err)
	}
	for _, noTotal := range []bool{true, false} {
		for offset := range 3 {
			for _, title := range read(noTotal, 10*offset).Items {
				if title.Key == core.MovieKey(1) || title.Key == core.MovieKey(13) {
					t.Errorf("without a total %v, page %d: the child is shown a title that is no longer theirs", noTotal, offset+1)
				}
			}
		}
	}
}
