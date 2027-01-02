package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type testOverlay struct{}

func (testOverlay) HideExceeding(key string, level int) (string, []any) {
	return "NOT EXISTS (SELECT 1 FROM test_overlay p WHERE p.key=" + key + " AND p.level>? AND p.proven=1)", []any{level}
}

func (testOverlay) ExceedingKeys(first string, level int) (string, []any) {
	return "SELECT key FROM test_overlay WHERE key>=" + first + " AND level>?", []any{level}
}

// childLibrary holds series, seasons and episodes that differ in all that a viewer's
// rules read, of the series and of their own.
func childLibrary(t *testing.T) (*Catalog, context.Context) {
	t.Helper()
	c, err := New(store.OpenTest(t), nil, config.Catalog{}, nil, WithSaferRatingSQL(testOverlay{}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	c.ownerCollectionLabels = true
	ctx := t.Context()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	rng := rand.New(rand.NewPCG(3, 17))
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
	for id := int64(1); id <= 60; id++ {
		show := core.Title{Key: core.ShowKey(id), Type: core.TypeShow, Title: fmt.Sprint("Series ", id), Released: date(), LastAirDate: now.AddDate(0, 0, -3),
			ContentRating: pick(ratings...), CollectionName: pick("", "", "Forest", "Hidden"), Adult: rng.IntN(20) == 0}
		if rng.IntN(5) == 0 {
			show.Keywords = []string{"erotica"}
		}
		if rng.IntN(4) == 0 {
			show.Genres = []string{" horror "}
		}
		titles = append(titles, show)
		for season := 0; season <= 3; season++ {
			titles = append(titles, core.Title{Key: core.SeasonKey(id, season), Type: core.TypeSeason, ShowKey: show.Key, Season: season, Title: "Season", Released: date(), ChildCount: 3 * rng.IntN(3)})
			// Some series have no stored episode, some only one that is adult or has no date.
			kind := id % 5
			if kind == 0 || kind == 1 && season != 2 || kind == 2 && season != 1 {
				continue
			}
			for episode := 1; episode <= 4; episode++ {
				e := core.Title{Key: core.EpisodeKey(id, season, episode), Type: core.TypeEpisode, ShowKey: show.Key, Season: season, Episode: episode, Title: "Episode", Released: date()}
				if kind == 1 {
					e.Released, e.Adult = now.AddDate(0, 0, -9), true
				}
				if kind == 2 {
					e.Released = time.Time{}
				}
				if rng.IntN(4) == 0 {
					e.ContentRating = pick(ratings...)
				}
				if rng.IntN(8) == 0 {
					e.Keywords = []string{pick("erotica", "clowns")}
				}
				// Most episodes have the genres of their series.
				if e.Genres = append([]string{"Drama"}, show.Genres...); rng.IntN(8) == 0 {
					e.Genres = []string{"Horror"}
				}
				titles = append(titles, e)
				if kind <= 2 {
					break
				}
			}
		}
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
	exec(`CREATE TABLE test_overlay(key BIGINT PRIMARY KEY, level INTEGER NOT NULL, proven INTEGER NOT NULL)`)
	exec(`CREATE TABLE IF NOT EXISTS collections_specs(id BIGINT PRIMARY KEY,builtin INTEGER NOT NULL DEFAULT 0,owner_user_id INTEGER NOT NULL DEFAULT 0,spec_json TEXT NOT NULL)`)
	exec(`CREATE TABLE IF NOT EXISTS collections_members(spec_id BIGINT NOT NULL,pos INTEGER NOT NULL,key BIGINT NOT NULL,shared INTEGER NOT NULL DEFAULT 1,PRIMARY KEY(spec_id,pos))`)
	exec(`INSERT INTO collections_specs(id,spec_json) VALUES(1,'{"name":"Forest"}')`)
	for id := range int64(6) {
		exec(`INSERT INTO collections_members(spec_id,pos,key) VALUES(1,?,?)`, id, core.ShowKey(5*id+3))
	}
	exec(`UPDATE catalog_titles SET browsable=0 WHERE type='show' AND key%11=0`)
	for _, id := range []int64{3, 4, 8, 9, 13, 14, 23, 24} {
		exec(`INSERT INTO catalog_owner_tags(key,tag) VALUES(?,'forest')`, core.ShowKey(id))
	}
	exec(`UPDATE catalog_titles SET manual_type=type WHERE type='season' AND key%7=0`)
	// Before their details are read again, titles have only their keywords.
	exec(`UPDATE catalog_titles SET enforcement_rating='',content_rating_rank=CASE WHEN content_rating='' THEN 0 ELSE content_rating_rank END WHERE key%3=0`)
	// An episode can be known as adult, or by its keywords alone, in a series that is not.
	exec(`UPDATE catalog_titles SET content_rating='',enforcement_rating='XXX',content_rating_rank=6,content_rating_source='manual' WHERE type='episode' AND key%13=0`)
	exec(`UPDATE catalog_titles SET content_rating='',enforcement_rating='',content_rating_rank=0,content_rating_source='manual' WHERE type='episode' AND key%13<>0 AND key IN (SELECT key FROM catalog_keywords)`)
	for _, title := range titles {
		if tag := rng.IntN(12); tag < 2 {
			exec(`INSERT INTO catalog_owner_tags(key,tag) VALUES(?,?) ON CONFLICT DO NOTHING`, title.Key, []string{"hidden", "forest"}[tag])
		}
		if rng.IntN(6) == 0 {
			exec(`INSERT INTO test_overlay(key,level,proven) VALUES(?,?,?)`, title.Key, 1+rng.IntN(5), rng.IntN(2))
		}
	}
	return c, ctx
}

// childViewers are the rules a total is asked with.
func childViewers() map[string]core.Filter {
	return map[string]core.Filter{
		"no limits":           {},
		"to TV-14":            {MaxContentRating: "TV-14"},
		"to TV-14, by Plex":   {MaxContentRating: "TV-14", SaferPlexRating: true},
		"from TV-14":          {MinContentRating: "TV-14"},
		"no TV-MA":            {ExcludeContentRatings: []string{"TV-MA"}},
		"only TV-PG":          {ContentRatings: []string{"TV-PG", "NR"}},
		"a label":             {IncludeCollectionNames: []string{"Forest"}},
		"a label nobody has":  {IncludeCollectionNames: []string{"Nothing"}},
		"not a label":         {ExcludeCollectionNames: []string{"Hidden"}},
		"no horror":           {ExcludeGenres: []string{"horror"}},
		"no clowns":           {ExcludeKeywords: []string{"clowns"}},
		"only tagged":         {RequireViewerTags: []string{"forest"}},
		"not tagged":          {ExcludeTags: []string{"hidden"}},
		"without some titles": {ExcludeKeys: []core.RatingKey{core.ShowKey(8), core.SeasonKey(9, 1), core.EpisodeKey(4, 1, 2), core.EpisodeKey(3, 2, 1)}},
		"all of it": {MaxContentRating: "TV-MA", SaferPlexRating: true, ExcludeContentRatings: []string{"TV-PG"}, ExcludeCollectionNames: []string{"Hidden"},
			ExcludeGenres: []string{"horror"}, ExcludeKeywords: []string{"clowns"}, ExcludeKeys: []core.RatingKey{core.EpisodeKey(13, 1, 2)}},
		"a library": {ExtraFallback: "show", ExtraRules: []core.LibraryExclusion{{Action: "hide", MediaType: "show", Match: "all",
			Rules: []core.CollectionRule{{Field: "contentRating", Op: "in", Value: json.RawMessage(`["TV-MA"]`)}}}}},
	}
}

func readTotal(t *testing.T, c *Catalog, query string, args []any) (total int) {
	t.Helper()
	if err := c.db.QueryRowContext(t.Context(), query, args...).Scan(&total); err != nil {
		t.Fatalf("%v\n%s", err, query)
	}
	return total
}

// The seasons of a library are counted by series. That is the number a look at each
// season gives, for every viewer and whatever episodes a series has stored.
func TestSeasonTotalBySeriesIsTheCountedOne(t *testing.T) {
	c, ctx := childLibrary(t)
	for name, viewer := range childViewers() {
		viewer.Type = core.TypeSeason
		where, args, err := c.storedSeasonsWhere(ctx, viewer, false)
		if err != nil {
			t.Fatal(err)
		}
		want := readTotal(t, c, "SELECT COUNT(*) FROM catalog_titles s JOIN catalog_titles t ON t.key=s.show_key WHERE "+where, args)
		query, args, ok, err := c.seasonTotalSQL(ctx, viewer)
		if err != nil || !ok {
			t.Fatalf("%s: not counted by series: %v", name, err)
		}
		if got := readTotal(t, c, query, args); got != want || got == 0 && name != "a label nobody has" {
			t.Errorf("%s: %d seasons by series, %d looked at one by one", name, got, want)
		}
	}
}

// The episodes a share may see are counted from the stored counts of their series. That
// is the number a look at each episode gives, also for those with a rating, keyword,
// genre, label or Plex rating of their own, and for those that have still to air.
func TestEpisodeTotalOfAShareIsTheCountedOne(t *testing.T) {
	c, ctx := childLibrary(t)
	for name, viewer := range childViewers() {
		viewer.Type = core.TypeEpisode
		rules := viewer
		rules.ExtraRules, rules.ExtraFallback = nil, ""
		viewer.ChildVisibility = &rules
		where, args, err := c.storedEpisodesWhere(ctx, viewer)
		if err != nil {
			t.Fatal(err)
		}
		want := readTotal(t, c, "SELECT COUNT(*) FROM catalog_titles e JOIN catalog_titles t ON t.key=e.show_key WHERE "+where, args)
		got, ok, err := c.countStoredEpisodesBySeries(ctx, viewer)
		if err != nil || !ok {
			t.Fatalf("%s: not counted by series: %v", name, err)
		}
		if got != want || got == 0 && name != "a label nobody has" {
			t.Errorf("%s: %d episodes by series, %d looked at one by one", name, got, want)
		}
	}
}

// A viewer with a label asks for the seasons page by page. The total is counted for the
// first page and kept for the next, until somebody changes a label.
func TestSeasonTotalOfALabelIsKept(t *testing.T) {
	c, _ := childLibrary(t)
	ctx := core.WithExactListingTotal(t.Context())
	viewer := core.Filter{Type: core.TypeSeason, ExcludeCollectionNames: []string{"Hidden"}}
	counted := func() (total, asked int) {
		t.Helper()
		stats, seen := store.WithQueryStats(ctx)
		total, err := c.CountStoredSeasons(stats, viewer)
		if err != nil {
			t.Fatal(err)
		}
		return total, int(seen.Queries())
	}
	c.FreezeCacheMinute()
	first, all := counted()
	again, kept := counted()
	if again != first || kept >= all {
		t.Fatalf("the next page's total is %d after %d, with %d questions after %d", again, first, kept, all)
	}
	var series int64
	where, args, err := c.storedSeasonsWhere(ctx, viewer, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.db.QueryRowContext(ctx, "SELECT MIN(t.key) FROM catalog_titles s JOIN catalog_titles t ON t.key=s.show_key WHERE "+where, args...).Scan(&series); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_owner_tags(key,tag) VALUES(?,'hidden')`, series); err != nil {
		t.Fatal(err)
	}
	if after, _ := counted(); after >= first {
		t.Fatalf("%d seasons after a series was labelled, %d before", after, first)
	}
}

// All tables a rule asks about an episode itself are in ownFacts. The counts by series
// look singly at the episodes with a row there, and nowhere else.
func TestOwnFactsAreAllARuleAsks(t *testing.T) {
	c, ctx := childLibrary(t)
	rules := core.Filter{MaxContentRating: "TV-MA", MinContentRating: "TV-G", SaferPlexRating: true, ContentRatings: []string{"TV-PG"}, ExcludeContentRatings: []string{"TV-14"},
		ExcludeGenres: []string{"horror"}, ExcludeKeywords: []string{"clowns"}, RequireViewerTags: []string{"forest"}, ExcludeTags: []string{"hidden"},
		IncludeCollectionNames: []string{"Forest"}, ExcludeCollectionNames: []string{"Hidden"}, ExcludeKeys: []core.RatingKey{core.EpisodeKey(4, 1, 2)}}
	conds, _ := c.childVisibilityConds(&rules)
	known := map[string]bool{ownFacts.keywords.table: true, ownFacts.genres.table: true, ownFacts.tags.table: true, "test_overlay": true}
	asked := map[string]bool{}
	for _, cond := range conds {
		for _, question := range strings.Split(cond, "FROM ")[1:] {
			table, about, _ := strings.Cut(question, " ")
			if about, _, _ = strings.Cut(about, "LIMIT"); strings.Contains(about, "e.key") {
				asked[table] = true
			}
		}
	}
	for table := range asked {
		if !known[table] {
			t.Errorf("a rule asks %s about an episode, but the counts by series don't look there", table)
		}
	}
	if len(asked) != len(known) {
		t.Errorf("a rule asks an episode in %v, expected all of %v", asked, known)
	}

	// The stored counts have the rank of an episode, not its enforcement rating. However
	// a rating is written, "adult without a certificate" has the rank of its own.
	unranked := func(after string) {
		t.Helper()
		if n := readTotal(t, c, `SELECT COUNT(*) FROM catalog_titles WHERE type='episode' AND enforcement_rating='XXX' AND content_rating_rank<>6`, nil); n != 0 {
			t.Errorf("%s: %d adult episodes without their rank", after, n)
		}
		if n := readTotal(t, c, `SELECT COUNT(*) FROM catalog_titles WHERE type='episode' AND enforcement_rating='XXX'`, nil); n == 0 {
			t.Errorf("%s: no adult episode to look at", after)
		}
	}
	show := core.Title{Key: core.ShowKey(900), Type: core.TypeShow, Title: "Series", Keywords: []string{"erotica"}, Released: c.now().AddDate(-1, 0, 0)}
	episode := core.Title{Key: core.EpisodeKey(900, 1, 1), Type: core.TypeEpisode, ShowKey: show.Key, Season: 1, Episode: 1, Title: "Episode", Released: c.now().AddDate(0, -1, 0)}
	own := episode
	own.Key, own.Episode, own.ContentRating, own.Keywords = core.EpisodeKey(900, 1, 2), 2, "TV-PG", []string{"erotica"}
	if err := c.upsertMany(ctx, []core.Title{show, episode, own}, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	unranked("saved with its series")
	if err := c.upsertMany(ctx, []core.Title{episode, own}, upsertOpts{}); err != nil {
		t.Fatal(err)
	}
	unranked("saved again from a list")
	if err := c.storeRating(ctx, show.Key, true, "", "", "tmdb", nil, false); err != nil {
		t.Fatal(err)
	}
	unranked("after its series was rated anew")
	if err := c.rankRatings(ctx); err != nil {
		t.Fatal(err)
	}
	unranked("ranked anew")
}
