package catalog

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
)

// A total leaves out the same titles as a page: the rule about adult keywords is only
// asked another way.
func TestKeywordsForManyTitlesHideTheSameOnes(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	rng := rand.New(rand.NewPCG(3, 11))
	words := append(contentrating.StrongAdultKeywords()[:4], contentrating.LeaningAdultKeywords()[:8]...)
	words = append(words, "heist", "space", "")
	var titles []core.Title
	for i := range 400 {
		title := core.Title{Key: core.MovieKey(int64(i + 1)), Type: core.TypeMovie, Title: "Title", ContentRating: []string{"", "", "R"}[i%3]}
		for range rng.IntN(5) {
			word := words[rng.IntN(len(words))]
			// The same word in two spellings is one keyword.
			title.Keywords = append(title.Keywords, word, []string{word, strings.ToUpper(word)}[rng.IntN(2)])
		}
		titles = append(titles, title)
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	// The rule is for titles whose details have not been read again since.
	if _, err := c.db.ExecContext(ctx, `UPDATE catalog_titles SET enforcement_rating='',content_rating_rank=CASE WHEN content_rating='' THEN 0 ELSE content_rating_rank END`); err != nil {
		t.Fatal(err)
	}
	read := func(where string) (keys []int64) {
		t.Helper()
		rows, err := c.db.QueryContext(ctx, `SELECT t.key FROM catalog_titles t WHERE `+where+` ORDER BY t.key`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var key int64
			if err := rows.Scan(&key); err != nil {
				t.Fatal(err)
			}
			keys = append(keys, key)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return keys
	}
	shown := sqlBlockUncertifiedAdult("t")
	many := forManyTitles(shown)
	want, got := read(shown), read(many)
	if len(want) == len(titles) || len(want) == 0 || !slices.Equal(got, want) {
		t.Fatalf("%d titles are shown, %d in a total", len(want), len(got))
	}
	// Two rules in one question, about two titles, and text that only begins like one.
	both := "x=1 AND " + shown + " OR " + sqlBlockUncertifiedAdult("e") + " AND y=" + adultKeywordsProbe + "t.key AND 1=1"
	if n := strings.Count(forManyTitles(both), adultKeywordsProbe); n != 1 || strings.Count(forManyTitles(both), "e.key IN (SELECT") != 1 {
		t.Fatalf("%d of the probes are left: %s", n, forManyTitles(both))
	}
}
