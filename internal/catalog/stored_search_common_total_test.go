package catalog

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The total of a word like "the" comes from its counters and the titles that
// are no plain part of the catalogue. It is the number a count of every title
// gives, whatever the release rules, the libraries and the clock.
func TestCommonWordTotalIsTheCountedOne(t *testing.T) {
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
	if credits, _, _, err := c.searchCreditRanks(ctx, "the", []core.MediaType{core.TypeMovie}); err != nil || credits == "" {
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
						read := func(from int) core.CanonicalSearchPage {
							c.commonWordTitles = from
							page, _, err := c.StoredRootSearchPage(core.WithSearchLocalOnly(ctx), query, types, filters, core.SearchPageOrder{}, 0, 5, nil, slices.Clone(extra), nil, nil)
							if err != nil {
								t.Fatal(err)
							}
							return page
						}
						want, got := read(math.MaxInt), read(1)
						if got.Total != want.Total || got.ExactTitlePrefix != want.ExactTitlePrefix || got.Named != want.Named {
							t.Errorf("%q, %s, config %d, %v later, %d live: %d titles, %d exact, named %t; counted %d, %d, %t", query, name, ci, clock, len(extra),
								got.Total, got.ExactTitlePrefix, got.Named, want.Total, want.ExactTitlePrefix, want.Named)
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
