package catalog

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	_ "github.com/braedonsaunders/ether/internal/mediaservers"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestStepAsideFacetCorrections(t *testing.T) {
	db := store.OpenTest(t)
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := t.Context()
	for i := int64(1); i <= 3; i++ {
		key := core.MovieKey(i)
		for _, q := range []string{
			`INSERT INTO catalog_titles(key,type,title,sort_title,released_ts,browsable,adult,detail) VALUES(?,'movie','Alpha','alpha',100,1,0,1)`,
			`INSERT INTO catalog_genres(key,genre) VALUES(?,'Drama')`,
		} {
			if _, err := db.ExecContext(ctx, q, int64(key)); err != nil {
				t.Fatal(err)
			}
		}
		if i < 3 {
			if _, err := db.ExecContext(ctx, `INSERT INTO media_server_hidden(protocol,key) VALUES('plex',?)`, int64(key)); err != nil {
				t.Fatal(err)
			}
		}
	}
	f := core.Filter{Type: core.TypeMovie, StepAsideProtocol: "plex", StepAsideRevision: 1, StepAsideSessionKeys: []core.RatingKey{core.MovieKey(1)}}
	where, args, err := c.browseWhere(f)
	if err != nil {
		t.Fatal(err)
	}
	for _, facet := range []string{"genre", "firstCharacter"} {
		got, ok, err := c.facetFromTally(ctx, f, facet, where, args)
		if err != nil || !ok || len(got) != 1 || got[0].Count != 2 {
			t.Fatalf("%s: got %+v ok=%v err=%v", facet, got, ok, err)
		}
	}
	got, ok, err := c.jumpTally(ctx, f)
	if err != nil || !ok || len(got) != 1 || got[0].Count != 2 {
		t.Fatalf("jump: got %+v ok=%v err=%v", got, ok, err)
	}
}

func TestDeferredEpisodeSeekUpgrade(t *testing.T) {
	ctx := t.Context()
	opts := store.Options{DataDir: t.TempDir()}
	old, _, err := store.OpenWith(store.WithMigrationCeiling(ctx, map[string]int{EpisodeSeekMigration: 2, EpisodeShowSortMigration: 2}), opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	opts.DeferredSQLiteVersions = map[string]int{EpisodeSeekMigration: 3, EpisodeShowSortMigration: 3}
	db, _, err := store.OpenWith(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	check := func(pending bool) {
		t.Helper()
		if c.episodeSortPending.Load() != pending {
			t.Fatalf("episode seek pending, want %v", pending)
		}
		for _, name := range []string{"catalog_episode_seek_year_desc", "catalog_season_popularity_asc", "catalog_episode_show_title_tie_desc"} {
			if (c.indexedBy(name) == "") != pending {
				t.Fatalf("hint %s pending=%v", name, pending)
			}
		}
		if _, err := c.BrowseStoredEpisodes(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeEpisode}, Sort: core.SortYear, Desc: true, NoTotal: true, Limit: 10}); err != nil {
			t.Fatal(err)
		}
	}
	check(true)
	if err := c.BuildClientSortIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	check(false)
}

func TestFranchiseCountRechecksUnsettledMembers(t *testing.T) {
	db := store.OpenTest(t)
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := t.Context()
	for i, stamp := range []int64{1, 1, 0, 4102444800, 1, 1} {
		key := int64(core.MovieKey(int64(i + 1)))
		if _, err := db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,title,sort_title,released_ts,browsable,adult,collection_id) VALUES(?,'movie','Movie','movie',?,1,0,?)`, key, stamp, 1+i/2); err != nil {
			t.Fatal(err)
		}
		if i < 2 {
			if _, err := db.ExecContext(ctx, `INSERT INTO media_server_hidden(protocol,key) VALUES('plex',?)`, key); err != nil {
				t.Fatal(err)
			}
		}
	}
	f := core.Filter{Type: core.TypeMovie, StepAsideProtocol: "plex", StepAsideRevision: 1}
	for _, want := range []int{1, 2} {
		page, total, err := c.FranchiseFilteredPage(ctx, f, 0, 10, 0, 0, true)
		if err != nil || total != want || len(page) != want {
			t.Fatalf("total=%d rows=%d err=%v want %d", total, len(page), err, want)
		}
		f.StepAsideSessionKeys = []core.RatingKey{core.MovieKey(1)}
	}
}
