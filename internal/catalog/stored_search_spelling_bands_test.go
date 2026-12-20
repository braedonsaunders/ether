package catalog

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Spelling bands follow each word's document count as titles are written,
// renamed and removed, the upgrade backfill rebuilds them from the
// spellings, and a misspelling reads at most storedSpellingCandidates words
// per signature, most frequent first, without changing the nearest words.
func TestSpellingBandsFollowFrequencyAndBoundTheRead(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	released := c.now().Add(-72 * time.Hour)
	// Twenty words share the deletion signature "qzxvb"; word i is in i+1
	// titles.
	var titles []core.Title
	var words []string
	for i := range 20 {
		word := "qzx" + string(rune('a'+i)) + "vb"
		words = append(words, word)
		for j := range i + 1 {
			titles = append(titles, core.Title{Key: core.MovieKey(int64(1000 + 100*i + j)), Type: core.TypeMovie,
				Title: fmt.Sprintf("%s Film", word), Released: released})
		}
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	check := func(when string) {
		t.Helper()
		// Every spelling has exactly one band row, at its word's band.
		var missing, wrong, extra int
		if err := c.db.QueryRowContext(ctx, `SELECT
			(SELECT COUNT(*) FROM catalog_search_spellings s JOIN catalog_search_frequency f ON f.gram='v:'||s.word
			 WHERE f.documents>0 AND NOT EXISTS (SELECT 1 FROM catalog_search_spelling_bands b WHERE b.signature=s.signature AND b.word=s.word)),
			(SELECT COUNT(*) FROM catalog_search_spelling_bands b JOIN catalog_search_frequency f ON f.gram='v:'||b.word
			 WHERE b.band<>ether_spelling_band(f.documents)),
			(SELECT COUNT(*) FROM catalog_search_spelling_bands b WHERE NOT EXISTS (
			 SELECT 1 FROM catalog_search_spellings s WHERE s.signature=b.signature AND s.word=b.word))`).Scan(&missing, &wrong, &extra); err != nil {
			t.Fatal(err)
		}
		if missing != 0 || wrong != 0 || extra != 0 {
			t.Fatalf("%s: %d spellings without a band, %d at the wrong band, %d band rows without a spelling", when, missing, wrong, extra)
		}
	}
	check("written")
	nearest := func(when string, want []string) {
		t.Helper()
		got, err := c.bandedSpellingMatches(ctx, "qzxvb", 1, spellingSignatures("qzxvb", 1))
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, match := range got {
			names = append(names, match.word)
		}
		if !slices.Equal(names, want) {
			t.Fatalf("%s: nearest words %v, want %v", when, names, want)
		}
	}
	// The most frequent six, as the unbounded read ranks them.
	nearest("written", []string{words[19], words[18], words[17], words[16], words[15], words[14]})

	// Word 15 (16 titles) drops below a power of two, and word 0 loses its
	// only title.
	renamed := []core.Title{titles[0]}
	for _, title := range titles {
		if title.Title == words[15]+" Film" {
			renamed = append(renamed, title)
			break
		}
	}
	for i := range renamed {
		renamed[i].Title = fmt.Sprintf("Other Film %d", i)
	}
	if err := c.upsertMany(ctx, renamed, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	check("renamed")
	var zero int
	if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_search_spelling_bands WHERE word=?`, words[0]).Scan(&zero); err != nil || zero != 0 {
		t.Fatalf("an emptied word keeps %d band rows (%v)", zero, err)
	}
	// Words 14 and 15 now tie at 15 documents and go in word order.
	nearest("renamed", []string{words[19], words[18], words[17], words[16], words[14], words[15]})

	// The read is bounded per signature, most frequent band first.
	plan, err := c.db.QueryContext(ctx, `EXPLAIN QUERY PLAN SELECT b.word FROM catalog_search_spelling_bands b
		WHERE b.signature=? ORDER BY b.band,b.word LIMIT ?`, "qzxvb", storedSpellingCandidates)
	if err == nil && store.DialectOf(c.db) == store.SQLite {
		for plan.Next() {
			var id, parent, unused int
			var detail string
			if err := plan.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			if detail != "SEARCH b USING PRIMARY KEY (signature=?)" {
				t.Fatalf("a signature's candidates are read by %q, want the ordered primary key", detail)
			}
		}
		plan.Close()
	} else if plan != nil {
		plan.Close()
	}

	// Spellings written before the bands are banded by the backfill.
	if _, err := c.db.ExecContext(ctx, `DELETE FROM catalog_search_spelling_bands`); err != nil {
		t.Fatal(err)
	}
	fill := fillSpellingBandsChunks(store.DialectOf(c.db))
	for cursor, chunks := "", 0; ; chunks++ {
		if chunks > 10 {
			t.Fatal("the backfill did not finish")
		}
		tx, err := c.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		next, done, err := fill(ctx, tx, cursor)
		if err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if done {
			break
		}
		cursor = next
	}
	check("backfilled")
}
