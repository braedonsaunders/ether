package plex

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// clearAllShelves clears until nothing is left to clear and returns after how many turns
// there was more.
func clearAllShelves(t *testing.T, s *Server) (turns int) {
	t.Helper()
	for {
		more, err := s.clearShelves()
		if err != nil {
			t.Fatal(err)
		}
		if !more {
			return turns
		}
		if turns++; turns > 10000 {
			t.Fatal("the shelves that are over don't get fewer")
		}
	}
}

type shelfStore struct {
	*Server
	t *testing.T
}

func newShelfStore(t *testing.T) shelfStore {
	s := newTestServer(testServerDeps{DB: store.OpenTest(t)})
	t.Cleanup(func() { s.Close() })
	return shelfStore{s, t}
}

func (s shelfStore) count(what string, args ...any) (n int) {
	s.t.Helper()
	if err := s.runtimeDB().QueryRowContext(s.t.Context(), `SELECT COUNT(*) FROM `+what, args...).Scan(&n); err != nil {
		s.t.Fatal(err)
	}
	return n
}

// older stores a shelf as beta 7 to 10 did, with a row for each title.
func (s shelfStore) older(name, hub string, expires int64, titles int) {
	s.t.Helper()
	db := s.runtimeDB()
	if _, err := db.ExecContext(s.t.Context(), `INSERT INTO plex_shelf_generations(generation,scope,path,keys_json,expires_at,member_count,hub_id,hub_published_at) VALUES(?,?,'/x','[]',?,?,?,1)`,
		name, shelfScopePrefix+"x", expires, titles, hub); err != nil {
		s.t.Fatal(err)
	}
	if _, err := db.ExecContext(s.t.Context(), `WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i<?)
		INSERT INTO plex_shelf_members(generation,ordinal,rating_key) SELECT CAST(? AS TEXT),i,1000000000000000+(i*7919)%100003 FROM n`, titles-1, name); err != nil {
		s.t.Fatal(err)
	}
}

func (s shelfStore) save(records ...shelfWrite) {
	s.t.Helper()
	batch := map[string]shelfWrite{}
	for i, record := range records {
		record.scope, record.path = shelfScopePrefix+"x", "/x"
		record.expires = s.now().Add(shelfKeptFor(publishedShelfScope{id: record.hubID})).Unix()
		record.hubPublishedAt, records[i] = int64(i)+2, record
		batch[record.generation] = record
	}
	if err := s.saveShelves(s.t.Context(), batch); err != nil {
		s.t.Fatal(err)
	}
}

// A server that comes from beta 7 to 10 has a row for each title of each shelf, a million of
// them. All go once they are over, however large one is and however slow the disk, and
// shelves are stored meanwhile.
func TestShelvesThatAreOverGoHoweverLarge(t *testing.T) {
	for name, c := range map[string]struct {
		titles, large int
		limit         time.Duration
	}{
		"large, as a server had them": {8800, 17, 0},
		"no turn of two gets done":    {40, 1, 1},
	} {
		t.Run(name, func(t *testing.T) {
			s := newShelfStore(t)
			s.shelfWriter.clearLimit = c.limit
			now := s.now()
			for i := range c.large {
				s.older(fmt.Sprintf("large-%d", i), "", now.Add(-2*time.Hour).Unix(), c.titles)
			}
			for i := range 40 {
				s.older(fmt.Sprintf("small-%d", i), "", now.Add(-time.Hour).Unix(), 3)
			}
			// Nobody finds one that was named by its source's revision, and it has time left.
			s.older("renamed", "", now.Add(shelfRetention-time.Hour).Unix(), c.titles)
			s.older("kept", "trending", now.Add(shelfRetention-time.Hour).Unix(), 3)
			for turns := 0; ; turns++ {
				more, err := s.clearShelves()
				if err != nil {
					t.Fatal(err)
				}
				if _, total, ok := s.shelfPageSource(t.Context(), "renamed"); ok && s.count(`plex_shelf_members WHERE generation='renamed'`) != total {
					t.Fatal("a shelf can be read of which a part is gone")
				}
				if turns == 1 {
					s.save(shelfWrite{generation: "new", keys: []core.RatingKey{1, 2}})
				}
				if !more {
					break
				}
				if turns > 10000 {
					t.Fatal("the shelves that are over don't get fewer")
				}
			}
			if shelves, members := s.count(`plex_shelf_generations`), s.count(`plex_shelf_members`); shelves != 2 || members != 3 {
				t.Errorf("%d shelves with %d member rows are left, want the new one and the one that is kept with 3", shelves, members)
			}
			if kept, _ := s.recoverShelf(t.Context(), "new"); !slices.Equal(kept.keys, []core.RatingKey{1, 2}) {
				t.Errorf("the new shelf has %v", kept.keys)
			}
		})
	}
}

// Storing a shelf never removes member rows of another one or of its own older self: there
// can be too many for the time that it has, and it would be tried again without end.
func TestStoringAShelfRemovesNoMemberRows(t *testing.T) {
	s := newShelfStore(t)
	now := s.now()
	s.older("again", "", now.Add(-time.Hour).Unix(), 50)
	s.older("superseded", "trending", now.Add(time.Hour).Unix(), 70)
	hub := func(name string) shelfWrite {
		return shelfWrite{generation: name, keys: []core.RatingKey{5}, hubID: "trending"}
	}
	s.save(shelfWrite{generation: "again", keys: []core.RatingKey{3, 4}}, hub("first"), hub("second"), hub("third"))
	if n := s.count(`plex_shelf_members`); n != 120 {
		t.Errorf("%d member rows are left, want all 120", n)
	}
	if got, total, ok := s.shelfPageSource(t.Context(), "again"); !ok || total != 2 || !slices.Equal(got.keys, []core.RatingKey{3, 4}) {
		t.Errorf("the shelf that is stored again has %d titles %v, %t", total, got.keys, ok)
	}
	for name, want := range map[string]bool{"superseded": false, "first": false, "second": true, "third": true} {
		if _, _, ok := s.shelfPageSource(t.Context(), name); ok != want {
			t.Errorf("%s is found %t, want %t", name, ok, want)
		}
	}
	clearAllShelves(t, s.Server)
	if shelves, members := s.count(`plex_shelf_generations`), s.count(`plex_shelf_members`); shelves != 3 || members != 50 {
		t.Errorf("%d shelves with %d member rows are left, want 3 with 50", shelves, members)
	}
	// Those that nobody reads go with the shelf.
	if _, err := s.runtimeDB().ExecContext(t.Context(), `UPDATE plex_shelf_generations SET expires_at=1`); err != nil {
		t.Fatal(err)
	}
	clearAllShelves(t, s.Server)
	if shelves, members := s.count(`plex_shelf_generations`), s.count(`plex_shelf_members`); shelves != 0 || members != 0 {
		t.Errorf("%d shelves with %d member rows are left", shelves, members)
	}
}
