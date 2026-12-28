package catalog

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The total of a search with seasons and episodes comes from their series. It is the
// number that a look at each of them gives, whatever the viewer may see: ratings of the
// series and of a single episode, labels, tags and keywords of either, dates to come,
// series without a date, and titles that have another key now.
func TestTotalOfEpisodesBySeriesIsTheCountedOne(t *testing.T) {
	c := newChunkTestCatalog(t)
	c.ownerCollectionLabels = true
	ctx := core.WithSearchLocalOnly(t.Context())
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	rng := rand.New(rand.NewPCG(9, 41))
	pick := func(values ...string) string { return values[rng.IntN(len(values))] }
	date := func() time.Time {
		switch rng.IntN(6) {
		case 0:
			return time.Time{}
		case 1:
			return now.Add(time.Duration(1+rng.IntN(48)) * time.Hour)
		}
		return now.Add(-time.Duration(1+rng.IntN(20_000)) * time.Hour)
	}
	ratings := []string{"", "", "TV-PG", "TV-MA", "TV-14", "de/16", "Rated TV-MA for violence"}
	var titles []core.Title
	for id := int64(1); id <= 40; id++ {
		show := core.Title{Key: core.ShowKey(id), Type: core.TypeShow, Title: pick("The Pine %d", "Harbour %d", "The"), Released: date(), LastAirDate: now.AddDate(0, 0, -3),
			ContentRating: pick(ratings...), CollectionName: pick("", "", "Forest", "Hidden")}
		show.Title = strings.ReplaceAll(show.Title, "%d", fmt.Sprint(id))
		if rng.IntN(5) == 0 {
			show.Keywords = []string{"erotica"}
		}
		titles = append(titles, show)
		for season := 1; season <= 2; season++ {
			titles = append(titles, core.Title{Key: core.SeasonKey(id, season), Type: core.TypeSeason, ShowKey: show.Key, Season: season, Title: pick("The Start", "Season"), Released: date(), ChildCount: 6})
			for episode := 1; episode <= 6; episode++ {
				e := core.Title{Key: core.EpisodeKey(id, season, episode), Type: core.TypeEpisode, ShowKey: show.Key, Season: season, Episode: episode,
					Title: pick("The Pine", "The", "Behind the Door", "Harbour"), Released: date()}
				if rng.IntN(6) == 0 {
					e.ContentRating = pick(ratings...)
				}
				if rng.IntN(12) == 0 {
					e.Keywords = []string{"erotica"}
				}
				titles = append(titles, e)
			}
		}
	}
	for id := int64(1); id <= 30; id++ {
		titles = append(titles, core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: pick("The Pine", "The", "Harbour"), Released: date(), ContentRating: pick("PG", "R", "")})
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := c.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec(`CREATE TABLE IF NOT EXISTS availability_hidden(kind TEXT NOT NULL,rating_key BIGINT NOT NULL,from_seq BIGINT NOT NULL,to_seq BIGINT NOT NULL,PRIMARY KEY(kind,rating_key,from_seq))`)
	exec(`CREATE TABLE IF NOT EXISTS availability_releases(rating_key BIGINT NOT NULL, state TEXT NOT NULL)`)
	exec(`CREATE TABLE IF NOT EXISTS collections_specs(id BIGINT PRIMARY KEY,builtin INTEGER NOT NULL DEFAULT 0,owner_user_id INTEGER NOT NULL DEFAULT 0,spec_json TEXT NOT NULL)`)
	exec(`CREATE TABLE IF NOT EXISTS collections_members(spec_id BIGINT NOT NULL,pos INTEGER NOT NULL,key BIGINT NOT NULL,shared INTEGER NOT NULL DEFAULT 1,PRIMARY KEY(spec_id,pos))`)
	exec(`INSERT INTO collections_specs(id,spec_json) VALUES(1,'{"name":"Forest"}')`)
	for id := range int64(6) {
		exec(`INSERT INTO collections_members(spec_id,pos,key) VALUES(1,?,?)`, id, core.ShowKey(5*id+1))
	}
	// Files of one library, of episodes that are out and of others.
	exec(`INSERT INTO local_roots(id,library_id,path,created_at,updated_at) VALUES(1,4,'/files',1,1)`)
	for id := range int64(60) {
		show := 1 + id%20
		exec(`INSERT INTO local_files(id,root_id,relpath,title_key,match_state,created_at,updated_at) VALUES(?,1,?,?,'matched',1,1)`, id+1, fmt.Sprint(id), core.ShowKey(show))
		exec(`INSERT INTO local_file_episodes(file_id,season,episode) VALUES(?,?,?)`, id+1, 1+rng.IntN(2), 1+rng.IntN(6))
		exec(`INSERT INTO libraries_catalogue_members(source_id,key) VALUES('local:4',?) ON CONFLICT DO NOTHING`, core.ShowKey(show))
	}
	// Before their details are read again, titles have only their keywords.
	exec(`UPDATE catalog_titles SET enforcement_rating='' WHERE key%3=0`)
	for _, title := range titles {
		switch rng.IntN(15) {
		case 0:
			exec(`INSERT INTO catalog_owner_tags(key,tag) VALUES(?,'hidden')`, title.Key)
		case 1:
			exec(`INSERT INTO catalog_owner_tags(key,tag) VALUES(?,'forest')`, title.Key)
		case 2:
			exec(`INSERT INTO catalog_identity_alias(old_key,canonical_key) VALUES(?,?)`, title.Key, core.MovieKey(1))
		}
	}
	all := func(change func(*core.Filter)) (filters []core.Filter) {
		for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow, core.TypeSeason, core.TypeEpisode} {
			f := core.Filter{Type: typ}
			change(&f)
			filters = append(filters, f)
		}
		return filters
	}
	series := core.Filter{Type: core.TypeEpisode, ExcludeContentRatings: []string{"TV-MA"}}
	files := func(change func(*core.Filter)) []core.Filter {
		return all(func(f *core.Filter) { f.CatalogueSources = []string{"local:4"}; change(f) })
	}
	scopes := map[string][]core.Filter{
		"and files": slices.Concat(all(func(*core.Filter) {}), files(func(*core.Filter) {})),
		"gated and files": slices.Concat(all(func(f *core.Filter) {
			f.GateShowAired, f.ShowGateCutoff, f.GateNow, f.ExcludeContentRatings = true, now.AddDate(0, 0, -30).Unix(), now.Unix(), []string{"TV-MA"}
		}), files(func(f *core.Filter) { f.ExcludeContentRatings = []string{"TV-MA"} })),
		"files":       files(func(*core.Filter) {}),
		"all":         all(func(*core.Filter) {}),
		"no TV-MA":    all(func(f *core.Filter) { f.ExcludeContentRatings = []string{"TV-MA", "R"} }),
		"only TV-PG":  all(func(f *core.Filter) { f.ContentRatings = []string{"TV-PG", "PG"} }),
		"to TV-14":    all(func(f *core.Filter) { f.MaxContentRating = "TV-14" }),
		"a label":     all(func(f *core.Filter) { f.IncludeCollectionNames = []string{"Forest"} }),
		"not a label": all(func(f *core.Filter) { f.ExcludeCollectionNames = []string{"Hidden"} }),
		"label and rating": all(func(f *core.Filter) {
			f.ExcludeCollectionNames, f.ExcludeContentRatings = []string{"Hidden"}, []string{"TV-MA"}
		}),
		"tags":          all(func(f *core.Filter) { f.ExcludeTags = []string{"hidden"} }),
		"episodes":      {{Type: core.TypeEpisode}},
		"seasons":       {{Type: core.TypeSeason}},
		"two libraries": {series, {Type: core.TypeEpisode, IncludeCollectionNames: []string{"Forest"}}},
		"without keys": all(func(f *core.Filter) {
			f.ExcludeKeys = []core.RatingKey{core.ShowKey(3), core.EpisodeKey(4, 1, 2), core.MovieKey(2)}
		}),
		"gated episodes": all(func(f *core.Filter) {
			f.GateShowAired, f.ShowGateCutoff, f.GateNow = true, now.AddDate(0, 0, -30).Unix(), now.Unix()
		}),
	}
	grouped := map[string]int{}
	for _, cfg := range []config.Catalog{{}, {ShowUpcomingMovies: true}} {
		c.UpdateConfig(cfg)
		setTestPolicies(t, c, cfg.Exclusions, cfg.VisibilityDefault)
		for name, filters := range scopes {
			var types []core.MediaType
			for _, f := range filters {
				if !slices.Contains(types, f.Type) {
					types = append(types, f.Type)
				}
			}
			for _, query := range []string{"the", "pine", "the pine", "a"} {
				read := func(ctx context.Context) core.CanonicalSearchPage {
					t.Helper()
					page, _, err := c.StoredRootSearchPage(ctx, query, types, filters, core.SearchPageOrder{}, 0, 500, nil, nil, nil, nil)
					if err != nil {
						t.Fatal(err)
					}
					return page
				}
				c.searchJudge = searchJudgeLimits{oneByOne: math.MaxInt, noExceptions: true}
				want := read(ctx)
				c.searchJudge = searchJudgeLimits{oneByOne: 1, noExceptions: true}
				stats, seen := store.WithQueryStats(ctx)
				got := read(stats)
				if got.Total != want.Total || got.ExactTitlePrefix != want.ExactTitlePrefix || got.Named != want.Named {
					t.Errorf("%q, %s, coming films %t: %d titles, %d exact, named %t; each looked at %d, %d, %t", query, name, cfg.ShowUpcomingMovies,
						got.Total, got.ExactTitlePrefix, got.Named, want.Total, want.ExactTitlePrefix, want.Named)
				}
				if len(got.Items) != got.Total || !slices.EqualFunc(got.Items, want.Items, func(a, b core.Title) bool { return a.Key == b.Key }) {
					t.Errorf("%q, %s, coming films %t: %d titles shown of %d", query, name, cfg.ShowUpcomingMovies, len(got.Items), got.Total)
				}
				for _, stmt := range seen.Statements() {
					if strings.Contains(stmt.SQL, " AS place") {
						grouped[name]++
						for _, alias := range []string{"s", "e"} {
							if strings.HasPrefix(stmt.SQL, "SELECT "+alias+".place") {
								grouped[name+" "+alias]++
							}
						}
					}
				}
			}
		}
	}
	// On PostgreSQL the rule about an episode's own keywords is not known yet as one that is
	// about the episode alone (childKeyRules). So these totals are counted there one title by
	// one: right, as has just been compared, but slower. Until that is cured the way they
	// are counted is asked on SQLite only.
	if store.DialectOf(c.db) == store.Postgres {
		return
	}
	for _, name := range []string{"all", "gated episodes", "gated and files", "no TV-MA", "a label"} {
		for _, kind := range []string{"s", "e"} {
			if grouped[name+" "+kind] == 0 {
				t.Errorf("%s: no %s was counted by series: %v", name, kind, grouped)
			}
		}
	}
	for _, name := range []string{"all", "no TV-MA", "only TV-PG", "to TV-14", "a label", "not a label", "label and rating", "tags", "episodes", "seasons", "two libraries", "gated episodes", "and files", "gated and files", "files"} {
		if grouped[name] == 0 {
			t.Errorf("%s was never counted by series", name)
		}
	}
}
