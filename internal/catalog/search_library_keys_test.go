package catalog

import (
	"context"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Which of the titles that a word finds outside the library are in it after all is what
// the database says, for each of them, also when that has just changed. It is asked only
// about those that the search file cannot tell.
func TestSearchKnowsWhatTheLibraryHolds(t *testing.T) {
	s := startSearchServer(t, t.TempDir())
	defer s.stop()
	random := rand.New(rand.NewPCG(4, 7))
	const titles = 400
	var keys []core.RatingKey
	for i := range int64(titles) {
		key, kind := core.MovieKey(i+1), core.TypeMovie
		if i%3 == 0 {
			key, kind = core.ShowKey(i+1), core.TypeShow
		}
		keys = append(keys, key)
		if i%7 == 0 {
			continue // not stored
		}
		s.exec(`INSERT INTO catalog_titles(key,type,title,popularity,browsable,adult) VALUES(?,?,'Pine',3,?,?)`, key, kind, min(1, random.IntN(5)), random.IntN(15)/14)
		if i%11 == 0 {
			s.exec(`INSERT INTO libraries_catalogue_members(source_id,key) VALUES(?,?)`, []string{"local:1", "manual:2", "collection:3"}[random.IntN(3)], key)
		}
	}
	change := func() {
		for range 25 {
			key := keys[random.IntN(titles)]
			switch random.IntN(5) {
			case 0:
				s.exec(`UPDATE catalog_titles SET browsable=1-browsable WHERE key=?`, key)
			case 1:
				s.exec(`UPDATE catalog_titles SET adult=1-adult WHERE key=?`, key)
			case 2:
				s.exec(`DELETE FROM catalog_titles WHERE key=?`, key)
			case 3:
				s.exec(`INSERT INTO catalog_identity_alias(old_key,canonical_key) VALUES(?,?) ON CONFLICT DO NOTHING`, key, core.MovieKey(9999))
			default:
				s.exec(`INSERT INTO catalog_titles(key,type,title,popularity,browsable) VALUES(?,?,'Pine',3,1) ON CONFLICT DO NOTHING`, key, map[bool]core.MediaType{true: core.TypeShow, false: core.TypeMovie}[key.Kind() == core.KindShow])
			}
		}
	}
	for round := range 12 {
		change()
		if round%2 == 0 {
			s.follow()
		}
		change()
		m, err := s.matchTitles(t.Context(), parseSearchQuery("pine"), []core.MediaType{core.TypeMovie}, false, false)
		if err != nil {
			t.Fatal(err)
		}
		want, err := s.askLibraryKeys(t.Context(), keys)
		if err != nil {
			t.Fatal(err)
		}
		ctx, stats := store.WithQueryStats(context.WithValue(t.Context(), titleMatchesKey{}, m))
		stats.TrackAllStatements()
		got, err := s.storedSearchLibraryKeys(ctx, keys)
		if err != nil {
			t.Fatal(err)
		}
		if len(want) < titles/8 || !maps.Equal(got, want) {
			t.Errorf("round %d: %d titles are in the library, want %d", round, len(got), len(want))
		}
		for _, stmt := range stats.Statements() {
			if strings.Contains(stmt.SQL, "FROM catalog_titles") && int(stmt.Rows) > len(want)/4 {
				t.Errorf("round %d: %d of %d titles are read", round, stmt.Rows, len(want))
			}
		}
	}
}

// Right after a start the file may know titles that the database does not, where that was
// put back from a copy. Only those that were written since are in doubt: of all others a
// search knows at once whether they are stored and whether the library holds them, for the
// first words are typed long before a slow disk has given those written again.
func TestSearchIsInDoubtOnlyAboutWhatWasWrittenLast(t *testing.T) {
	for _, back := range []bool{false, true} {
		dir := t.TempDir()
		database := filepath.Join(dir, "ether.db")
		random := rand.New(rand.NewPCG(8, 2))
		s := startSearchServer(t, dir)
		var keys []core.RatingKey
		for i := range 300 {
			keys = append(keys, movie(i+1))
			if i%3 > 0 {
				s.exec(`INSERT INTO catalog_titles(key,type,title,popularity,browsable) VALUES(?,'movie','Pine',3,?)`, movie(i+1), min(1, random.IntN(4)))
			}
		}
		s.settle(true)
		// The journal goes on from here: without it the file would be made anew.
		s.exec(`UPDATE catalog_titles SET popularity=4 WHERE key=?`, movie(2))
		s.stop()
		old := filepath.Join(t.TempDir(), "old.db")
		copyFile(t, database, old)
		s = startSearchServer(t, dir)
		const written = 60
		for range written {
			key := keys[random.IntN(len(keys))]
			switch random.IntN(3) {
			case 0:
				s.exec(`UPDATE catalog_titles SET browsable=1-browsable WHERE key=?`, key)
			case 1:
				s.exec(`DELETE FROM catalog_titles WHERE key=?`, key)
			default:
				s.exec(`INSERT INTO catalog_titles(key,type,title,popularity,browsable) VALUES(?,'movie','Pine',3,1) ON CONFLICT DO NOTHING`, key)
			}
		}
		// The server dies when what is in memory has been saved, before the database knows.
		if _, err := s.follow().SaveMemory(t.Context()); err != nil {
			t.Fatal(err)
		}
		s.stop()
		if back {
			_ = os.Remove(database + "-wal")
			copyFile(t, old, database)
		}
		s = startSearchServer(t, dir)
		m, err := s.matchTitles(t.Context(), parseSearchQuery("pine"), []core.MediaType{core.TypeMovie}, false, false)
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.WithValue(t.Context(), titleMatchesKey{}, m)
		want, err := s.askLibraryKeys(ctx, keys)
		if err != nil {
			t.Fatal(err)
		}
		held, err := s.surelyInLibrary(ctx, keys)
		if err != nil {
			t.Fatal(err)
		}
		notStored := s.notStored(ctx, keys)
		absent, gone := 0, 0
		for _, key := range keys {
			var stored bool
			if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM catalog_titles WHERE key=?)`, key).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if held[key] && !want[key] || notStored(key) && stored {
				t.Errorf("put back %v: title %d: held %v, not stored %v, but the database has it %v, in the library %v", back, key, held[key], notStored(key), stored, want[key])
			}
			if !stored {
				gone++
				if notStored(key) {
					absent++
				}
			}
		}
		if len(held) < len(want)-written || absent < gone-written || len(held) == 0 || absent == 0 {
			t.Errorf("put back %v: certain of %d of %d titles in the library, and of %d of %d that are not stored", back, len(held), len(want), absent, gone)
		}
		if got, err := s.storedSearchLibraryKeys(ctx, keys); err != nil || !maps.Equal(got, want) {
			t.Errorf("put back %v: %d titles are in the library, want %d, %v", back, len(got), len(want), err)
		}
		s.want("after the start")
		if s.searchFile.doubtful.Load() != nil {
			t.Error("still in doubt")
		}
		s.stop()
	}
}
