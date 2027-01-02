package catalog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/searchfile"
	"github.com/braedonsaunders/ether/internal/store"
)

// searchServer is one start of a server on a database file with its search file
// beside it.
type searchServer struct {
	*Catalog
	dir string
	t   *testing.T
}

func startSearchServer(t *testing.T, dir string) *searchServer {
	t.Helper()
	db, err := store.OpenPath(t.Context(), filepath.Join(dir, "ether.db"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(db, nil, config.Catalog{}, nil, WithSearchFile(dir, ""))
	if err != nil {
		t.Fatal(err)
	}
	s := &searchServer{Catalog: c, dir: dir, t: t}
	c.searchFile.mu.Lock()
	err = c.openSearchFile(t.Context())
	c.searchFile.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *searchServer) follow() *searchfile.Index {
	s.t.Helper()
	s.searchFile.mu.Lock()
	defer s.searchFile.mu.Unlock()
	ix := s.searchFile.index.Load()
	if done, err := s.followSearchChanges(s.t.Context(), ix, 1<<30); err != nil || !done {
		s.t.Fatal(done, err)
	}
	return ix
}

func (s *searchServer) settle(save bool) {
	s.t.Helper()
	if done, err := s.settleSearchFile(s.t.Context(), s.follow(), save); err != nil || !done {
		s.t.Fatal(done, err)
	}
}

// stop ends the server as a crash does: nothing is saved.
func (s *searchServer) stop() {
	s.Close()
	if err := s.db.Close(); err != nil {
		s.t.Fatal(err)
	}
}

func (s *searchServer) add(key core.RatingKey, name string) {
	s.t.Helper()
	typ := core.TypeMovie
	if key >= core.ShowKey(0) {
		typ = core.TypeShow
	}
	if err := s.upsertMany(s.t.Context(), []core.Title{{Key: key, Type: typ, Title: name, Released: time.Unix(1_000_000_000, 0), Popularity: float64(key % 90)}}, upsertOpts{browsable: true}); err != nil {
		s.t.Fatal(err)
	}
	// Somebody with many titles and somebody with this one, whose name is of the title.
	n := int64(key) % 1_000_000
	s.exec(`DELETE FROM catalog_credits WHERE key=?`, key)
	s.exec(`INSERT INTO catalog_credits(key,person_tmdb,name) VALUES(?,?,?),(?,?,?)`, key, 1+n%5, "Ann Many", key, 100+n, name+" Junior")
}

func (s *searchServer) exec(q string, args ...any) {
	s.t.Helper()
	if _, err := s.db.ExecContext(s.t.Context(), q, args...); err != nil {
		s.t.Fatalf("%s: %v", q, err)
	}
}

// want compares the file with the database, title by title.
func (s *searchServer) want(why string) {
	s.t.Helper()
	ctx := s.t.Context()
	ix := s.follow()
	titles, _, err := s.readSearchTitles(ctx, "t.key>0 ORDER BY t.key")
	if err != nil {
		s.t.Fatal(err)
	}
	snapshot := ix.Snapshot()
	if snapshot.Len() != len(titles) {
		s.t.Fatalf("%s: the file has %d titles, the database %d", why, snapshot.Len(), len(titles))
	}
	words := map[string][]core.RatingKey{}
	for _, t := range titles {
		ord, ok := snapshot.Find(t.Key)
		if !ok || snapshot.Rank(ord) != t.Rank || snapshot.Kind(ord) != t.Kind || snapshot.Year(ord) != t.Year {
			s.t.Fatalf("%s: title %d is not what the database has", why, t.Key)
		}
		for _, name := range append(t.Own, t.Other...) {
			for _, word := range searchWords(name) {
				if !slices.Contains(words[word], core.RatingKey(t.Key)) {
					words[word] = append(words[word], core.RatingKey(t.Key))
				}
			}
		}
	}
	for word, keys := range words {
		set, err := ix.Match(ctx, snapshot, searchfile.Token(word, false), false)
		if err != nil {
			s.t.Fatal(err)
		}
		var got []core.RatingKey
		for _, ord := range set {
			got = append(got, core.RatingKey(snapshot.Key(ord)))
		}
		slices.Sort(keys)
		if !slices.Equal(got, keys) {
			s.t.Fatalf("%s: %q finds %v, want %v", why, word, got, keys)
		}
	}
	// The words, for typing errors, are what a new file would have.
	fresh, err := searchfile.Open(ctx, "", searchLanguage)
	if err != nil {
		s.t.Fatal(err)
	}
	defer fresh.Close()
	if err := fresh.Fill(ctx, searchfile.State{}, nil, func(_ context.Context, after int64) ([]searchfile.Title, error) {
		if after > 0 {
			return nil, nil
		}
		return titles, nil
	}, nil, nil); err != nil {
		s.t.Fatal(err)
	}
	if got, want := snapshot.Words(), fresh.Snapshot().Words(); !maps.Equal(got, want) {
		s.t.Fatalf("%s: the words are %v, want %v", why, got, want)
	}
	// Nobody new is missing at once, and after a lap everybody is as in the database.
	people, err := s.readPeople(ctx, "credits>0 ORDER BY person_tmdb")
	if err != nil {
		s.t.Fatal(err)
	}
	var ids []int64
	for _, p := range people {
		ids = append(ids, p.ID)
	}
	if strangers, err := ix.Strangers(ctx, ids); err != nil || len(strangers) > 0 {
		s.t.Fatalf("%s: the file does not have the people %v, %v", why, strangers, err)
	}
	s.searchFile.mu.Lock()
	defer s.searchFile.mu.Unlock()
	for s.searchFile.lap.wanted = true; s.searchFile.lap.wanted || s.searchFile.lap.going; {
		if err := s.lookAtPeople(ctx, ix); err != nil {
			s.t.Fatal(err)
		}
	}
	if had, err := ix.PeopleAfter(ctx, 0, 1<<39); err != nil || !slices.Equal(had, people) {
		s.t.Fatalf("%s: the people are %v, %v, want %v", why, had, err, people)
	}
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	in, err := os.Open(from)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.Create(to)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
}

func movie(n int) core.RatingKey { return core.MovieKey(int64(n)) }

// The file has what the database has after any end of the server, and after the
// two were put back from copies of different age.
func TestSearchFileFollowsTheDatabase(t *testing.T) {
	filled := func(t *testing.T) *searchServer {
		s := startSearchServer(t, t.TempDir())
		for i := 1; i <= 40; i++ {
			s.add(movie(i), fmt.Sprintf("Pine House %d", i))
		}
		s.exec(`INSERT INTO catalog_alt_titles(key,title) VALUES(?,'Vanished')`, movie(3))
		s.want("after the first titles")
		return s
	}
	change := func(s *searchServer, from, n int) {
		for i := from; i < from+n; i++ {
			s.add(movie(i), fmt.Sprintf("River %d", i))
		}
	}
	databaseFiles := func(dir string) string { return filepath.Join(dir, "ether.db") }
	// copied ends the server, so that its files are whole, and starts it again.
	reopen := func(s *searchServer) *searchServer {
		s.stop()
		return startSearchServer(s.t, s.dir)
	}

	t.Run("titles go, change and get other names", func(t *testing.T) {
		s := filled(t)
		defer s.stop()
		s.exec(`DELETE FROM catalog_alt_titles WHERE title='Vanished'`)
		s.exec(`DELETE FROM catalog_titles WHERE key=?`, movie(7))
		s.exec(`UPDATE catalog_titles SET title='Misspelt' WHERE key=?`, movie(8))
		s.want("after changes")
		s.exec(`UPDATE catalog_titles SET title='Spelt',popularity=80,adult=0 WHERE key=?`, movie(8))
		s.exec(`UPDATE catalog_titles SET adult=1 WHERE key=?`, movie(9))
		s.exec(`UPDATE catalog_titles SET key=? WHERE key=?`, movie(900), movie(10))
		s.want("after more changes")
	})
	t.Run("seasons and episodes", func(t *testing.T) {
		s := filled(t)
		defer s.stop()
		for i := range 5 {
			s.exec(`INSERT INTO catalog_titles(key,type,title,show_key,season,episode) VALUES(?,'episode',?,?,1,?)`, core.EpisodeKey(5, 1, i+1), fmt.Sprintf("The Storm %d", i), core.ShowKey(5), i+1)
		}
		s.want("after new episodes")
		s.exec(`UPDATE catalog_titles SET title='Calm' WHERE key=?`, core.EpisodeKey(5, 1, 2))
		s.exec(`DELETE FROM catalog_titles WHERE key=?`, core.EpisodeKey(5, 1, 3))
		s.want("after an episode got its name")
		before := s.position()
		s.exec(`UPDATE catalog_titles SET summary='Rain.',title='Calm' WHERE key=?`, core.EpisodeKey(5, 1, 2))
		if after := s.position(); after != before {
			t.Fatalf("an episode written again with the same name moved the journal from %d to %d", before, after)
		}
	})
	t.Run("crashes", func(t *testing.T) {
		s := filled(t)
		change(s, 20, 10)
		s = reopen(s)
		s.want("changes nobody had read")
		change(s, 25, 10)
		s.follow()
		s = reopen(s)
		s.want("changes that were read and not settled")
		change(s, 10, 5)
		s.settle(false)
		change(s, 12, 5)
		s = reopen(s)
		s.want("a word taken, numbers not saved")
		change(s, 1, 5)
		s.settle(true)
		s = reopen(s)
		s.want("everything saved")
		// The database took the next word and the server ended before the file did.
		s.exec(`UPDATE catalog_title_change_consumers SET epoch=? WHERE name=?`, s.searchFile.index.Load().State().Next, s.searchFile.name)
		change(s, 3, 5)
		first := s.searchFile.index.Load().State().Word
		s = reopen(s)
		s.want("between the two words")
		if s.searchFile.index.Load().State().Word != first {
			t.Fatal("a new file was made, the old one was good")
		}
		s.settle(true)
		s = reopen(s)
		s.want("after that")
		s.stop()
	})
	for _, after := range []int{3, 30} {
		t.Run(fmt.Sprintf("the database put back, then %d changes by another version", after), func(t *testing.T) {
			for _, settled := range []bool{false, true} {
				s := filled(t)
				s.settle(true)
				s.stop()
				old := filepath.Join(t.TempDir(), "old.db")
				copyFile(t, databaseFiles(s.dir), old)
				s = startSearchServer(t, s.dir)
				change(s, 1, 12)
				s.exec(`UPDATE catalog_titles SET title='Misspelt' WHERE key=?`, movie(38))
				s.follow()
				if settled {
					s.settle(false)
				}
				s.stop()
				_ = os.Remove(databaseFiles(s.dir) + "-wal")
				copyFile(t, old, databaseFiles(s.dir))
				db, err := store.OpenPath(t.Context(), databaseFiles(s.dir))
				if err != nil {
					t.Fatal(err)
				}
				for i := range after {
					if _, err := db.Exec(`UPDATE catalog_titles SET title=? WHERE key=?`, fmt.Sprintf("Lake %d", i), movie(5+i)); err != nil {
						t.Fatal(err)
					}
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				s = startSearchServer(t, s.dir)
				s.want(fmt.Sprintf("settled %v", settled))
				s.stop()
			}
		})
	}
	t.Run("an older search file put back", func(t *testing.T) {
		s := filled(t)
		s.settle(true)
		s.stop()
		old := filepath.Join(t.TempDir(), "old-search.db")
		copyFile(t, filepath.Join(s.dir, searchFileName), old)
		s = startSearchServer(t, s.dir)
		change(s, 1, 12)
		s.settle(true)
		s.stop()
		_ = os.Remove(filepath.Join(s.dir, searchFileName) + "-wal")
		copyFile(t, old, filepath.Join(s.dir, searchFileName))
		s = startSearchServer(t, s.dir)
		s.want("with the older file")
		s.stop()
	})
	t.Run("both copied, and both go on", func(t *testing.T) {
		s := filled(t)
		s.settle(true)
		s.stop()
		other := t.TempDir()
		for _, name := range []string{"ether.db", searchFileName} {
			copyFile(t, filepath.Join(s.dir, name), filepath.Join(other, name))
		}
		for i, dir := range []string{s.dir, other} {
			s := startSearchServer(t, dir)
			change(s, 1+10*i, 7+i)
			s.settle(true)
			s = reopen(s)
			s.want(dir)
			s.stop()
		}
	})
	t.Run("away too long", func(t *testing.T) {
		s := filled(t)
		s.settle(true)
		word := s.searchFile.index.Load().State().Word
		s.exec(`UPDATE catalog_title_change_consumers SET name='search:elsewhere@5'||substr(name,1,0) WHERE name=?`, s.searchFile.name)
		s.stop()
		s = startSearchServer(t, s.dir)
		if s.searchFile.index.Load().State().Word == word {
			t.Fatal("a server whose place in the journal is gone went on with its old file")
		}
		change(s, 4, 3)
		s.settle(true)
		var others int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM catalog_title_change_consumers WHERE name LIKE 'search:elsewhere%'`).Scan(&others); err != nil || others != 0 {
			t.Fatal("a server away for years still keeps the journal from being cleared", others, err)
		}
		s.want("with a new file")
		s.stop()
	})
}

func (s *searchServer) position() int64 {
	s.t.Helper()
	position, err := (&Mirror{db: s.db}).TitleChangePosition(s.t.Context())
	if err != nil {
		s.t.Fatal(err)
	}
	return position
}

// The journal is cleared in pieces behind its slowest reader.
func TestTitleChangesAreClearedInPieces(t *testing.T) {
	s := startSearchServer(t, t.TempDir())
	defer s.stop()
	s.exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?) INSERT INTO catalog_title_changes(key,seq) SELECT i,i FROM n`, 2*prunedAtOnce+10)
	s.settle(true)
	var left int
	if err := s.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM catalog_title_changes`).Scan(&left); err != nil || left != 1 {
		t.Fatal(left, err)
	}
}

// Whatever is left of the file, the server starts and makes a new one.
func TestUselessSearchFileIsMadeAgain(t *testing.T) {
	for name, spoil := range map[string]func(path string) error{
		"empty":     func(path string) error { return os.WriteFile(path, nil, 0o600) },
		"cut short": func(path string) error { return os.Truncate(path, 20000) },
		"no database": func(path string) error {
			return os.WriteFile(path, bytes.Repeat([]byte("nothing "), 9000), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := startSearchServer(t, t.TempDir())
			for i := 1; i <= 40; i++ {
				s.add(movie(i), fmt.Sprintf("Pine House %d", i))
			}
			s.settle(true)
			s.stop()
			_ = os.Remove(filepath.Join(s.dir, searchFileName) + "-wal")
			if err := spoil(filepath.Join(s.dir, searchFileName)); err != nil {
				t.Fatal(err)
			}
			s = startSearchServer(t, s.dir)
			defer s.stop()
			s.want("with a new file")
		})
	}
}

// A file made from an empty catalogue takes in all that comes later, through
// the worker's own turns.
func TestSearchFileOfAnEmptyCatalogueFillsUp(t *testing.T) {
	s := startSearchServer(t, t.TempDir())
	defer s.stop()
	const titles = 10*searchFollowBatch + 1
	s.exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
		INSERT INTO catalog_titles(key,type,title,year,popularity) SELECT 1000000000000000+i,'movie','Pine '||i,1990,3 FROM n`, titles)
	for turn := range 3 {
		s.writeGen.Add(1)
		s.keepSearchFile(t.Context(), time.Now().Add(time.Duration(turn)*time.Minute))
	}
	snapshot := s.searchFile.index.Load().Snapshot()
	if snapshot.Len() != titles || snapshot.NamesWith(fmt.Sprint(titles)) != 1 {
		t.Fatalf("%d of %d titles are in the file, the last one in %d names", snapshot.Len(), titles, snapshot.NamesWith(fmt.Sprint(titles)))
	}
}

// Names are kept as this version folds them. If this fails, change
// searchNamesForm together with what is expected here, so that every server
// makes its file again.
func TestSearchNamesFormKeepsPace(t *testing.T) {
	var b strings.Builder
	for _, name := range []string{"The Matrix", "Amélie", "Spider-Man: No Way Home", "千と千尋の神隠し", "기생충", "Москва слезам не верит", "M*A*S*H", "An Officer & a Gentleman", "Ærøskøbing Straße", "Rocky IV", "สวัสดี โลก", "L'Été"} {
		words := foldedSearchName(name)
		fmt.Fprintf(&b, "%s|", words)
		for _, word := range strings.Fields(words) {
			fmt.Fprintf(&b, "%v,%v;", isSearchArticle(word), searchLanguage.Parts(word))
		}
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(b.String()))
	if got := fmt.Sprintf("%s:%x", searchNamesForm, h.Sum64()); got != "1:7f6ccd8a0de5c1f7" {
		t.Fatalf("names are folded as %s\n%s", got, b.String())
	}
}

// Who searches right after a start waits the moment until the file is open. The way
// without it takes far longer on a slow disk, and the more so beside the opening.
func TestSearchRightAfterAStartWaitsForTheFile(t *testing.T) {
	s := startSearchServer(t, t.TempDir())
	if err := s.upsertMany(t.Context(), []core.Title{{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Pine", Released: time.Unix(1_000_000_000, 0)}}, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	s.settle(true)
	s.stop()

	db, err := store.OpenPath(t.Context(), filepath.Join(s.dir, "ether.db"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(db, nil, config.Catalog{}, nil, WithSearchFile(s.dir, ""))
	if err != nil {
		t.Fatal(err)
	}
	next := &searchServer{Catalog: c, dir: s.dir, t: t}
	defer next.stop()
	c.searchFile.mu.Lock() // it is not open yet
	c.OpenSearchFile()
	ready := make(chan bool)
	go func() {
		ok, err := c.StoredSearchReady(t.Context())
		if err != nil {
			t.Error(err)
		}
		ready <- ok
	}()
	select {
	case ok := <-ready:
		t.Fatalf("the search did not wait: ready %v", ok)
	case <-time.After(50 * time.Millisecond):
	}
	gone, leave := context.WithCancel(t.Context())
	leave()
	if _, err := c.StoredSearchReady(gone); err == nil {
		t.Error("a search nobody waits for goes on waiting")
	}
	c.searchFile.mu.Unlock()
	if !<-ready {
		t.Error("the file is open and the search does not use it")
	}
}

// Where a file has to be made, which takes a while, nobody waits for it.
func TestSearchDoesNotWaitForANewFile(t *testing.T) {
	dir := t.TempDir()
	s := startSearchServer(t, dir)
	s.stop()
	if err := os.WriteFile(filepath.Join(dir, searchFileName), []byte("this is no search file at all"), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenPath(t.Context(), filepath.Join(dir, "ether.db"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(db, nil, config.Catalog{}, nil, WithSearchFile(dir, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer (&searchServer{Catalog: c, dir: dir, t: t}).stop()
	if _, err := c.StoredSearchReady(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// A new file begins with a line in the database. Where somebody writes for long, whoever
// searches is answered without the file, and doesn't wait until they are done.
func TestSearchDoesNotWaitForWhoeverWrites(t *testing.T) {
	for _, onDisk := range []bool{true, false} {
		t.Run(fmt.Sprintf("on disk %v", onDisk), func(t *testing.T) {
			db := store.OpenTest(t)
			if store.DialectOf(db) == store.SQLite {
				var err error // the one in memory has a single connection
				if db, err = store.OpenPath(t.Context(), filepath.Join(t.TempDir(), "ether.db")); err != nil {
					t.Fatal(err)
				}
				defer db.Close()
			}
			var opts []Option
			if onDisk {
				opts = append(opts, WithSearchFile(t.TempDir(), ""))
			}
			c, err := New(db, nil, config.Catalog{}, nil, opts...)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if err := c.upsertMany(t.Context(), []core.Title{{Key: movie(1), Type: core.TypeMovie, Title: "Pine", Released: time.Unix(1_000_000_000, 0)}}, upsertOpts{detail: true, browsable: true}); err != nil {
				t.Fatal(err)
			}
			writer, err := db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Rollback()
			if _, err := writer.ExecContext(t.Context(), `UPDATE catalog_titles SET popularity=7`); err != nil {
				t.Fatal(err)
			}
			search := func() bool {
				t.Helper()
				ctx := core.WithSearchLocalOnly(t.Context())
				_, handled, err := c.StoredRootSearchPage(ctx, "pine", []core.MediaType{core.TypeMovie}, []core.Filter{{Type: core.TypeMovie}}, core.SearchPageOrder{}, 0, 5, nil, nil, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				return handled
			}
			for range 2 {
				if search() {
					t.Fatal("answered from a file that cannot be there yet")
				}
			}
			found, err := c.Search(core.WithSearchLocalOnly(t.Context()), "pine", []core.MediaType{core.TypeMovie}, 5)
			if err != nil || len(found) != 1 {
				t.Errorf("%d titles are found without it, %v", len(found), err)
			}
			if err := writer.Rollback(); err != nil {
				t.Fatal(err)
			}
			for !search() { // made as soon as that is over
				c.searchFile.restUntil.Store(0)
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

// Somebody new is found at once with their title. That another has fewer credits, or
// another name, the file learns in the lap that goes on while the server runs.
func TestPeopleComeIntoTheFileWithTheirTitles(t *testing.T) {
	s := startSearchServer(t, t.TempDir())
	defer s.stop()
	s.add(movie(1), "Pine")
	s.add(movie(2), "Pine")
	find := func(name string) (ids []int64) {
		t.Helper()
		people, err := s.MatchPeople(t.Context(), strings.Fields(name), 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range people {
			ids = append(ids, p.TMDB)
		}
		return ids
	}
	turn := func(after time.Duration) {
		t.Helper()
		s.writeGen.Add(1)
		s.keepSearchFile(t.Context(), time.Now().Add(after))
	}
	turn(0)
	if ids := find("pine junior"); !slices.Equal(ids, []int64{101, 102}) {
		t.Fatalf("found are %v", ids)
	}
	// Guests of an episode are in no title that the journal notes.
	s.exec(`INSERT INTO catalog_credits(key,person_tmdb,name) VALUES(?,900,'Guest Pine'),(?,102,'Pine Junior')`, core.EpisodeKey(5, 1, 1), core.EpisodeKey(5, 1, 1))
	s.exec(`DELETE FROM catalog_credits WHERE key=? AND person_tmdb=101`, movie(1))
	turn(time.Minute)
	for i := range 6 { // nothing is written any more: the lap goes round and rests
		s.keepSearchFile(t.Context(), time.Now().Add(time.Duration(i+2)*time.Hour))
	}
	if ids := find("pine"); !slices.Equal(ids, []int64{102, 900}) {
		t.Errorf("after a lap %v", ids)
	}
	if s.searchFile.lap.going {
		t.Error("the lap does not end")
	}
}

// A save clears the journal behind the file. A search that is still running must not
// take what was in it for certain.
func TestSaveInTheMiddleOfASearch(t *testing.T) {
	s := startSearchServer(t, t.TempDir())
	defer s.stop()
	s.add(movie(1), "Pine")
	s.follow()
	applied := s.searchFile.index.Load().Snapshot().Applied()
	both := []core.RatingKey{movie(1), movie(2)}
	if _, ok := s.changedSince(t.Context(), applied, both); !ok {
		t.Fatal("nothing has been saved yet")
	}
	s.add(movie(2), "Pine")
	s.settle(true)
	if changed, ok := s.changedSince(t.Context(), applied, both); ok {
		t.Errorf("only %v are taken for changed", changed)
	}
}

// While the file is being made nobody is told that there is nothing, or how much, or
// that a title is not in the library: not by the page, not by who looks for people or
// picks a title, and also where it was finished in the middle of the search.
func TestSearchWhileTheFileIsMadeSaysThatMoreIsComing(t *testing.T) {
	s := startSearchServer(t, t.TempDir())
	defer s.stop()
	s.exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<12000)
		INSERT INTO catalog_titles(key,type,title,year,popularity,released_ts,browsable,detail) SELECT 1000000000000000+i,'movie','Pine '||i,1990,3,1000000000,1,1 FROM n`)
	s.exec(`INSERT INTO catalog_credits(key,person_tmdb,name) VALUES(?,77,'Pine Someone')`, movie(12000))
	whole := s.searchFile.index.Load()
	checked := 0
	partly := func(ix *searchfile.Index) {
		checked++
		s.searchFile.index.Store(ix)
		defer s.searchFile.index.Store(whole)
		types := []core.MediaType{core.TypeMovie}
		var last *titleMatches
		for query, want := range map[string]int{"pine 1": 5, "pine 11999": 0} {
			ctx, pending := core.WithSearchPending(core.WithSearchLocalOnly(core.WithCatalogViewer(t.Context(), &core.User{ID: 7})))
			page, handled, err := s.StoredRootSearchPage(ctx, query, types, []core.Filter{{Type: core.TypeMovie}}, core.SearchPageOrder{}, 0, 5, nil, nil, nil, nil)
			if err != nil || !handled || len(page.Items) < want || !page.NoTotal || !pending.Pending() {
				t.Errorf("%q: %d titles, without a total %v, more is coming %v, %v", query, len(page.Items), page.NoTotal, pending.Pending(), err)
			}
			if last, err = s.matchTitles(ctx, parseSearchQuery(query), types, false, false); err != nil {
				t.Fatal(err)
			}
		}
		if people, err := s.MatchPeople(t.Context(), []string{"someone"}, 5); err != nil || len(people) != 1 {
			t.Errorf("the people found are %v, %v", people, err)
		}
		picked, err := s.Search(WithTitlePicker(t.Context()), "pine 11999", types, 5)
		if err != nil || len(picked) == 0 || picked[0].Key != movie(11999) {
			t.Errorf("picked are %d titles, %v", len(picked), err)
		}
		if s.notStored(context.WithValue(t.Context(), titleMatchesKey{}, last), []core.RatingKey{movie(11999)})(movie(11999)) {
			t.Error("a title that is not in the file yet is taken for not stored")
		}
	}
	other, err := searchfile.Open(t.Context(), filepath.Join(t.TempDir(), "other.db"), searchLanguage)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := other.Fill(t.Context(), searchfile.State{Word: 1, Next: 2}, nil, func(ctx context.Context, after int64) ([]searchfile.Title, error) {
		titles, _, err := s.readSearchTitles(ctx, "t.key>? ORDER BY t.key LIMIT ?", after, 2000)
		return titles, err
	}, s.everybodyCredited, func() {
		if checked == 0 {
			partly(other)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if checked == 0 || other.Snapshot().Part() {
		t.Errorf("looked at %d times, at the end more is coming: %v", checked, other.Snapshot().Part())
	}
}

// A search that runs while the file is given up goes the other way, and does not end in
// an error.
func TestSearchWhoseFileIsGivenUpIsNotHandled(t *testing.T) {
	s := startSearchServer(t, t.TempDir())
	defer s.stop()
	s.add(movie(1), "Pine")
	ix := s.follow()
	ctx := core.WithSearchLocalOnly(core.WithCatalogViewer(t.Context(), &core.User{ID: 7}))
	gone := func(context.Context, bool, int) ([]core.Title, error) {
		s.searchFile.index.Store(nil)
		return nil, errors.Join(errors.New("sql: database is closed"), ix.Close())
	}
	_, handled, err := s.StoredRootSearchPage(ctx, "pine", []core.MediaType{core.TypeMovie}, []core.Filter{{Type: core.TypeMovie}}, core.SearchPageOrder{}, 0, 5, nil, nil, gone, nil)
	if err != nil || handled {
		t.Errorf("handled %v, %v", handled, err)
	}
}
