package catalog

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The list reaches every table through the show or a key, whatever else the
// catalogue has: statistics of a large one must not make SQLite index it anew
// for each read.
func TestStoredEpisodeListQueryPlanStaysWithTheShow(t *testing.T) {
	c := newChunkTestCatalog(t)
	defer c.Close()
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("SQLite query plan")
	}
	const numbers = `WITH RECURSIVE episodes(n) AS (VALUES (0) UNION ALL SELECT n+1 FROM episodes WHERE n<39999) `
	const key = `4000000000000000+10000000*(1+n/100)+10000*((n%100)/10)+n%10+1`
	for _, fill := range []string{
		numbers + `INSERT INTO catalog_titles(key,type,show_key,show_tmdb,season,episode,released_ts) SELECT ` + key + `,'episode',2000000000000001+n/100,1+n/100,(n%100)/10,n%10+1,1 FROM episodes`,
		`INSERT INTO catalog_titles(key,type,show_key,show_tmdb,season,episode) SELECT DISTINCT 3000000000000000+show_tmdb*10000+season,'season',show_key,show_tmdb,season,0 FROM catalog_titles WHERE type='episode'`,
		`INSERT INTO catalog_titles(key,type,tmdb_id) SELECT DISTINCT show_key,'show',show_tmdb FROM catalog_titles WHERE type='episode'`,
		numbers + `INSERT INTO catalog_order_episodes(show_key,provider,order_kind,season,episode,episode_key,absolute,air_date) SELECT 2000000000000001+n/100,'tvdb','dvd',(n%100)/10,n%10+1,` + key + `,0,'2025-01-02' FROM episodes`,
		`INSERT INTO catalog_order_seasons(show_key,provider,order_kind,season,season_key,title,summary,poster,air_date,episode_count,fetched_at) SELECT DISTINCT show_key,provider,order_kind,season,0,'','','','',10,1 FROM catalog_order_episodes`,
		numbers + `INSERT INTO catalog_episode_release(key,earliest_ts) SELECT ` + key + `,1 FROM episodes`,
		numbers + `INSERT INTO catalog_episode_provider_air(key,air_ts) SELECT ` + key + `,1 FROM episodes`,
		numbers + `INSERT INTO catalog_title_overrides(key,field,source_value,value) SELECT ` + key + `,'title','','' FROM episodes WHERE n%50=0`,
	} {
		if _, err := c.db.ExecContext(t.Context(), fill); err != nil {
			t.Fatal(err)
		}
	}
	show := &core.Title{Key: core.ShowKey(7), Type: core.TypeShow, IDs: core.IDs{TMDB: 7}}
	made := &core.Title{Key: core.RatingKey(core.ShowKey(core.AllocatedTitleBase + 7)), Type: core.TypeShow, ManualType: "show"}
	for _, analyzed := range []bool{false, true} {
		if analyzed {
			if _, err := c.db.ExecContext(t.Context(), `ANALYZE`); err != nil {
				t.Fatal(err)
			}
		}
		for _, tc := range []struct {
			show  *core.Title
			order core.EpisodeOrder
		}{{show, tmdbAired}, {show, core.EpisodeOrder{Source: core.MetadataTMDB, Kind: "group:arcs"}},
			{show, core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderDVD}}, {made, manualAired}} {
			query, args := c.episodeListQuery(tc.show, tc.order)
			plan := explainPlanLines(t, t.Context(), c, query, args...)
			for _, step := range strings.Split(plan, " | ") {
				for _, table := range []string{"t", "h", "s", "p", "r", "d", "named", "own"} {
					if strings.HasPrefix(step, "SCAN "+table+" ") || step == "SCAN "+table {
						t.Errorf("%v, analyzed %v: %s", tc.order, analyzed, step)
					}
				}
				if strings.Contains(step, "AUTOMATIC") {
					t.Errorf("%v, analyzed %v: %s", tc.order, analyzed, step)
				}
			}
			if !strings.Contains(plan, "SEARCH e USING INDEX catalog_titles_children (show_key=?)") {
				t.Error("the catalogue's own episodes are not sought by show")
			}
			if t.Failed() {
				t.Fatalf("%v, analyzed %v:\n%s", tc.order, analyzed, strings.ReplaceAll(plan, " | ", "\n"))
			}
		}
	}
}
