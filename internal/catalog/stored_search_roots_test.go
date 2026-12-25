package catalog

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Films and shows sought in a list of episodes are those a walk of the list
// finds, with the same ranks and in the same order.
func TestRootPostingsAreThoseOfTheWalk(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("PostgreSQL reads the lists in one fixed statement")
	}
	ctx := t.Context()
	released := c.now().Add(-72 * time.Hour)
	names := []string{"Episode", "Episode 5", "The Last Episode", "Episodes of a Life 5", "Season 2 Episode 5", "Epistle"}
	var titles []core.Title
	for i := range 240 {
		title := core.Title{Key: core.MovieKey(int64(500 + i)), Type: core.TypeMovie, Title: names[i%len(names)], Released: released,
			Popularity: float64(i * 11 % 280), VoteCount: i * 17 % 6000}
		switch i % 4 {
		case 1:
			title.Key, title.Type = core.ShowKey(int64(500+i)), core.TypeShow
		case 2:
			key, ok := core.AllocatedKey(core.KindMovie, int64(i+1))
			if !ok {
				t.Fatal("no key")
			}
			title.Key = key
		}
		titles = append(titles, title)
	}
	for i := range 300 {
		episode := core.Title{Key: core.EpisodeKey(501, 1+i/20, 1+i%20), Type: core.TypeEpisode, ShowKey: core.ShowKey(501), Season: 1 + i/20, Episode: 1 + i%20,
			Title: fmt.Sprintf("Episode %d", 1+i%20), Released: released}
		if i%3 == 0 {
			episode.Key, _ = core.AllocatedKey(core.KindEpisode, int64(i+1))
		}
		titles = append(titles, episode)
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	read := func(arms []storedPostingArm, prefix int, count bool) (rows []string) {
		source := c.renderStoredPostingRanks(ctx, arms, "", nil, prefix, count)
		result, err := c.db.QueryContext(ctx, "SELECT key,MAX(name_rank),MAX(score) FROM ("+source.sql+") GROUP BY key ORDER BY 3 DESC,1", source.args...)
		if err != nil {
			t.Fatal(err)
		}
		defer result.Close()
		for result.Next() {
			var hit core.TitleSearchKey
			if err := result.Scan(&hit.Key, &hit.NameRank, &hit.Score); err != nil {
				t.Fatal(err)
			}
			rows = append(rows, fmt.Sprint(hit.Key, hit.NameRank, hit.Score))
		}
		if err := result.Err(); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	if _, err := c.db.ExecContext(ctx, "UPDATE catalog_search_frequency SET episodes=1000000 WHERE episodes>0"); err != nil {
		t.Fatal(err)
	}
	sought := 0
	for _, types := range [][]core.MediaType{{core.TypeMovie, core.TypeShow}, {core.TypeMovie}, {core.TypeShow}} {
		for _, query := range []string{"episode", "episode 5", "epi", "episo", "season 2", "season 2 episode", "5", "the last episode"} {
			parsed := parseSearchQuery(query)
			arms, err := c.storedPostingArms(ctx, parsed, types, false, false)
			if err != nil {
				t.Fatal(err)
			}
			pages, counts := childArmsBelowRoots(arms), consolidateSingleTermPostings(parsed, rootNameArms(arms))
			pages, counts, err = c.seekRootPostings(ctx, pages, counts)
			if err != nil {
				t.Fatal(err)
			}
			for _, arms := range [][]storedPostingArm{pages, counts} {
				walked := slices.Clone(arms)
				for i := range walked {
					if walked[i].roots {
						sought++
					}
					walked[i].roots = false
				}
				for _, prefix := range []int{0, 1, 7, 50, 400} {
					count := prefix == 0
					got, want := read(arms, prefix, count), read(walked, prefix, count)
					if !slices.Equal(got, want) {
						t.Fatalf("%q in %v, first %d:\n got %d %s\nwant %d %s", query, types, prefix, len(got), strings.Join(got, "\n"), len(want), strings.Join(want, "\n"))
					}
				}
			}
		}
	}
	if sought < 20 {
		t.Fatalf("only %d lists were sought", sought)
	}
	// A search for episodes too walks its lists as before.
	arms, err := c.storedPostingArms(ctx, parseSearchQuery("episode"), []core.MediaType{core.TypeMovie, core.TypeEpisode}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if arms, _, err = c.seekRootPostings(ctx, arms, nil); err != nil || slices.ContainsFunc(arms, func(arm storedPostingArm) bool { return arm.roots }) {
		t.Fatalf("a list was sought though episodes are asked for: %v", err)
	}
}
