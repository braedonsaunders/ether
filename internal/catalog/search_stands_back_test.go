package catalog

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// While somebody searches, or waits for a page, the file of names reads nothing for itself:
// not the titles that changed, not those written last, not the people. Between two people it
// takes one step and no more. And when people are there all the time, it still comes to its
// end.
func TestFileOfNamesReadsNothingBesideASearch(t *testing.T) {
	const titles = 12 * searchStep
	behind := func(t *testing.T) *searchServer {
		dir := t.TempDir()
		s := startSearchServer(t, dir)
		s.add(movie(1), "Quiet Harbour")
		s.settle(true)
		s.exec(`WITH RECURSIVE n(i) AS (SELECT 10 UNION ALL SELECT i+1 FROM n WHERE i<?)
			INSERT INTO catalog_titles(key,type,title,popularity,browsable) SELECT 1000000000000000+i,'movie','Pine '||i,3,1 FROM n`, titles+9)
		s.exec(`INSERT INTO catalog_credits(key,person_tmdb,name) SELECT key,key-1000000000000000,'Somebody '||key FROM catalog_titles WHERE key>=?`, movie(10))
		// Half of them are in the file when the server dies, the others have only changed.
		s.exec(`DELETE FROM catalog_title_changes WHERE key>=?`, movie(10+titles/2))
		s.follow()
		s.exec(`UPDATE catalog_titles SET popularity=5 WHERE key>=?`, movie(10+titles/2))
		s.stop()
		return startSearchServer(t, dir)
	}
	work := func(s *searchServer, atMost standsBack) (*store.QueryStats, context.CancelFunc, <-chan struct{}) {
		ctx, stats := store.WithQueryStats(s.t.Context())
		ctx, cancel := context.WithCancel(behindSearches(ctx, atMost))
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.keepSearchFile(ctx, time.Now())
		}()
		return stats, cancel, done
	}
	t.Run("somebody waits for a page", func(t *testing.T) {
		s := behind(t)
		defer s.stop()
		if s.searchFile.doubtful.Load() == nil {
			t.Fatal("nothing was written last")
		}
		var stats *store.QueryStats
		looks, steps, most, before := 0, 0, int64(0), int64(-1)
		began := make(chan struct{})
		// Seven looks somebody is there, then a moment nobody.
		defer store.CountPeople(s.db, func() bool {
			<-began
			looks++
			rows := stats.Rows()
			if looks%8 == 1 {
				if before >= 0 {
					most = max(most, rows-before)
					steps++
				}
				before = rows
			} else if rows != before {
				t.Errorf("look %d: %d rows were read beside whoever waits", looks, rows-before)
			}
			return looks%8 != 0
		})()
		var done <-chan struct{}
		var cancel context.CancelFunc
		stats, cancel, done = work(s, standsBack{time.Hour, time.Hour})
		defer cancel()
		close(began)
		<-done
		if steps < titles/searchStep || most > titles+4*searchStep { // with a list of what has changed
			t.Errorf("%d steps, one of %d rows", steps, most)
		}
		s.want("after that")
	})
	t.Run("somebody has just searched", func(t *testing.T) {
		s := behind(t)
		defer s.stop()
		var looked atomic.Int64
		defer store.CountPeople(s.db, func() bool {
			looked.Add(1)
			s.searchFile.asked.Store(time.Now().UnixNano()) // and again, and again
			return false
		})()
		stats, cancel, done := work(s, standsBack{time.Hour, time.Hour})
		for i := 0; i < 20; i++ {
			time.Sleep(searchBackPoll)
		}
		if rows := stats.Rows(); rows != 0 || looked.Load() == 0 {
			t.Errorf("%d rows were read right behind a search, after %d looks", rows, looked.Load())
		}
		cancel()
		<-done
	})
	t.Run("a new title comes before all that have changed", func(t *testing.T) {
		s := behind(t)
		defer s.stop()
		s.exec(`UPDATE catalog_titles SET popularity=6 WHERE key>=?`, movie(10))
		s.exec(`INSERT INTO catalog_titles(key,type,title,popularity,browsable) VALUES(?,'movie','Brand New',3,1)`, movie(9000))
		ix := s.searchFile.index.Load()
		applied := ix.State().Applied
		defer store.CountPeople(s.db, func() bool { return true })()
		_, cancel, done := work(s, standsBack{time.Hour, time.Millisecond})
		for known := false; !known; time.Sleep(searchBackPoll) {
			_, known = ix.Snapshot().Find(int64(movie(9000)))
		}
		if ix.State().Applied != applied || s.searchFile.doubtful.Load() == nil {
			t.Error("the others came first")
		}
		cancel()
		<-done
	})
	t.Run("a title that comes while the changed ones are taken in", func(t *testing.T) {
		s := behind(t)
		defer s.stop()
		s.exec(`UPDATE catalog_titles SET popularity=6 WHERE key>=?`, movie(10))
		ix, looks := s.searchFile.index.Load(), 0
		defer store.CountPeople(s.db, func() bool {
			if looks++; looks == 9 { // the list, and some steps, are behind it
				s.exec(`INSERT INTO catalog_titles(key,type,title,popularity,browsable) VALUES(?,'movie','Brand New',3,1)`, movie(9000))
			}
			return true
		})()
		ctx := behindSearches(t.Context(), standsBack{time.Millisecond, time.Millisecond})
		turns, came := 0, 0
		for now := time.Now(); ; now = now.Add(time.Minute) {
			turns++
			s.keepSearchFile(ctx, now)
			if _, known := ix.Snapshot().Find(int64(movie(9000))); known {
				break
			}
			if looks >= 9 {
				came++
			}
		}
		var last int64
		if err := s.db.QueryRow(`SELECT MAX(seq) FROM catalog_title_changes`).Scan(&last); err != nil {
			t.Fatal(err)
		}
		if came > 1 || last-ix.State().Applied < 100 {
			t.Errorf("found %d turns after it came, when %d changes were left", came, last-ix.State().Applied)
		}
		for ix.State().Applied <= last {
			turns++
			s.keepSearchFile(ctx, time.Now().Add(time.Duration(turns)*time.Minute))
		}
		s.want("in the end")
	})
	t.Run("titles that stay unknown to it are read ahead once", func(t *testing.T) {
		s := behind(t)
		defer s.stop()
		const hidden = 300
		s.exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
			INSERT INTO catalog_titles(key,type,title,adult) SELECT 1000000000020000+i,'movie','Not For Children',1 FROM n`, 2*hidden)
		s.exec(`DELETE FROM catalog_titles WHERE key>?`, movie(20000+hidden)) // before the file saw them
		s.exec(`UPDATE catalog_titles SET popularity=7 WHERE key BETWEEN ? AND ?`, movie(10), movie(9+titles))
		people := true
		defer store.CountPeople(s.db, func() bool { return people })()
		ctx, stats := store.WithQueryStats(behindSearches(t.Context(), standsBack{time.Millisecond, time.Millisecond}))
		stats.TrackAllStatements()
		var last int64
		if err := s.db.QueryRow(`SELECT MAX(seq) FROM catalog_title_changes`).Scan(&last); err != nil {
			t.Fatal(err)
		}
		ix, turns := s.searchFile.index.Load(), 0
		now := time.Now()
		look := func() { now = now.Add(time.Minute + time.Second); s.keepSearchFile(ctx, now) }
		for ; ix.State().Applied <= last; turns++ {
			if turns > 40 {
				t.Fatal("it doesn't come to its end")
			}
			look()
		}
		rows := map[string]int64{}
		for _, stmt := range stats.Statements() {
			if strings.Contains(stmt.SQL, "FROM catalog_titles t WHERE") {
				rows["titles"] += stmt.Rows
			}
			if strings.HasPrefix(stmt.SQL, "SELECT key,seq") {
				rows["changes"] += stmt.Rows
			}
		}
		// Each adult one is read ahead and in its turn, and so is each of the others that the
		// file did not have; the rest in their turn.
		if most := int64(2*hidden + 3*titles); rows["titles"] > most {
			t.Errorf("%d titles were read in %d turns, want at most %d", rows["titles"], turns, most)
		}
		if most := int64(3 * (2*hidden + titles)); rows["changes"] > most {
			t.Errorf("%d changes were listed in %d turns, want at most %d", rows["changes"], turns, most)
		}
		s.want("in the end")
		// Now nothing is left, and with nobody there nothing is read.
		people = false
		for range 5 {
			look() // the people come round, and it is saved
		}
		before := stats.Rows()
		s.exec(`UPDATE catalog_titles SET popularity=8 WHERE key=?`, movie(20001))
		look()
		if read := stats.Rows() - before; read > 12 {
			t.Errorf("%d rows were read for one title for adults", read)
		}
	})
	t.Run("the database is not told before all is done", func(t *testing.T) {
		s := behind(t)
		defer s.stop()
		people := true
		defer store.CountPeople(s.db, func() bool { return people })()
		ctx := behindSearches(t.Context(), standsBack{time.Millisecond, time.Millisecond})
		s.searchFile.saved = time.Now().Add(-2 * searchSaveEvery)
		word, now := s.searchFile.index.Load().State().Word, time.Now()
		s.keepSearchFile(ctx, now)
		if s.searchFile.doubtful.Load() == nil {
			t.Fatal("all is done at once")
		}
		if s.searchFile.index.Load().State().Word != word || !s.searchFile.worded.IsZero() {
			t.Error("it is taken for told")
		}
		people = false
		s.keepSearchFile(ctx, now.Add(2*time.Second))
		if state := s.searchFile.index.Load().State(); state.Word == word || state.Saved != state.Applied {
			t.Errorf("told %v, saved until %d of %d", state.Word != word, state.Saved, state.Applied)
		}
	})
	t.Run("people are there all the time", func(t *testing.T) {
		s := behind(t)
		defer s.stop()
		defer store.CountPeople(s.db, func() bool { return true })()
		for turn := 0; s.searchFile.doubtful.Load() != nil || s.searchFile.index.Load().Snapshot().Len() != titles+1; turn++ {
			if turn > 2*titles/searchStep {
				t.Fatal("it doesn't come to its end")
			}
			_, cancel, done := work(s, standsBack{time.Millisecond, time.Millisecond})
			<-done
			cancel()
			s.searchFile.looked = time.Time{}
		}
		if s.searchFile.doubtful.Load() != nil || s.searchFile.index.Load().Snapshot().Len() != titles+1 {
			t.Errorf("the file has %d titles, want %d", s.searchFile.index.Load().Snapshot().Len(), titles+1)
		}
	})
}
