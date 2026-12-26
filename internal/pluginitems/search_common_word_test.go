package pluginitems

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	_ "github.com/braedonsaunders/ether/internal/catalog" // the name rule, as an SQL function
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

// The best matches of a word that very many items hold are those of a search
// that scores every item, with the same scores and in the same order.
func TestCommonWordRanksAreThoseOfTheWholeList(t *testing.T) {
	ctx := t.Context()
	s, db := openTestService(t, Options{DisableWriteChunkBudget: true})
	if store.DialectOf(db) != store.SQLite {
		t.Skip("PostgreSQL reads the whole list")
	}
	const pluginID = "community.commonword"
	kind := func(key string) plugins.MediaKindMeta {
		return plugins.MediaKindMeta{
			Key: key, Label: key, Library: plugins.KindLibraryDecl{Name: key},
			Levels: []plugins.KindLevel{{Key: "album", Label: "Album"}, {Key: "track", Label: "Track", Playable: true}},
			Fields: []plugins.KindField{{Key: "popularity", Type: "float", Label: "Popularity"}, {Key: "note", Type: "string", Label: "Note"}},
			Browse: plugins.KindBrowseDecl{Search: true, SearchFields: []string{"note"}},
			Sync:   plugins.KindSyncDecl{Mode: plugins.KindSyncPull},
		}
	}
	rng := rand.New(rand.NewPCG(3, 9))
	names := []string{"The Song %d", "Behind the Song %d", "Song %d", "Theatre %d", "A Song for the Road %d", "Song of Songs %d"}
	named := []string{"The", "the", "THE!", "The The", "A The", "T.H.E.", "T He", "Thé", "The ½", "The 2", "An A", "A", "A A", "...a", "The A", "A-ha", "A B"}
	// Popularity: of every item its own, of few, of none.
	libraries := map[core.LibraryID]func(int) any{
		60: func(int) any { return rng.Float64() * 1e6 },
		61: func(i int) any { return []any{nil, 0, 5, 5, 5, 700, 2_000_000, 9_000_000}[i%8] },
		62: func(int) any { return nil },
	}
	for library, popularity := range libraries {
		decl := kind(fmt.Sprintf("music%d", library))
		if _, err := s.UpsertKind(ctx, pluginID, library, decl, false); err != nil {
			t.Fatal(err)
		}
		items := []core.KindItem{{ID: "root", Level: "album", Title: "Root"}}
		for i := range 4000 {
			item := core.KindItem{ID: fmt.Sprint("item", i), Level: []string{"track", "album"}[i%9/8], Title: fmt.Sprintf(names[rng.IntN(len(names))], i),
				Fields: map[string]json.RawMessage{"note": rawJSON(t, []string{"", "the best", "a"}[rng.IntN(3)])}}
			if item.Level == "track" {
				item.ParentID = "root"
			}
			if i%400 < len(named) {
				item.Title = named[i%400]
				if i%800 >= 400 {
					item.SortTitle = "zz"
				}
			}
			if i%97 == 5 {
				item.SortTitle = []string{"the", "The Second", "zz"}[i%3]
			}
			if value := popularity(i); value != nil {
				item.Fields["popularity"] = rawJSON(t, value)
			}
			items = append(items, item)
		}
		if _, err := s.UpsertItems(ctx, pluginID, decl.Key, items); err != nil {
			t.Fatal(err)
		}
	}
	answered := map[string]int{}
	for library := range libraries {
		decl := kind(fmt.Sprintf("music%d", library))
		policy := TitleRankPolicy{Decl: decl, LevelTypes: map[core.MediaType][]string{core.TypeMovie: {"album", "track"}},
			MusicLevels: map[core.MediaRole][]string{core.MediaRoleAlbum: {"album"}, core.MediaRoleTrack: {"track"}}}
		for _, query := range []string{"the", "a", "The", "the song", "song"} {
			for _, levels := range [][]string{nil, {"album"}, {"none"}} {
				read := func(best int) (rows []searchRankRow, ok bool) {
					q := SearchQuery{NoTotal: true, Query: query, LibraryID: library, Levels: levels, Best: best}
					rank, ok, err := s.commonWordRanks(ctx, q, policy, false, false)
					if best == 0 {
						rank, _, err = s.StoredSearchRanks(ctx, q, policy, false, false)
					}
					if err != nil {
						t.Fatal(err)
					}
					if rank.SQL == "" {
						return nil, ok
					}
					result, err := db.QueryContext(ctx, "SELECT key,name_rank,score,popularity FROM ("+rank.SQL+") ORDER BY CASE WHEN name_rank>0 THEN 0 ELSE 1 END,score DESC,popularity DESC,key", rank.Args...)
					if err != nil {
						t.Fatal(err)
					}
					defer result.Close()
					for result.Next() {
						var row searchRankRow
						if err := result.Scan(&row.key, &row.name, &row.score, &row.popularity); err != nil {
							t.Fatal(err)
						}
						rows = append(rows, row)
					}
					return rows, ok
				}
				want, _ := read(0)
				// The form for counting has the same items under the same names.
				whole, _, err := s.StoredSearchRanks(ctx, SearchQuery{NoTotal: true, Query: query, LibraryID: library, Levels: levels}, policy, false, false)
				if err != nil {
					t.Fatal(err)
				}
				var differ int
				if err := db.QueryRowContext(ctx, "SELECT (SELECT COUNT(*) FROM (SELECT key,name_rank FROM ("+whole.SQL+") EXCEPT SELECT key,name_rank FROM ("+whole.CountSQL+")))+"+
					"(SELECT COUNT(*) FROM (SELECT key,name_rank FROM ("+whole.CountSQL+") EXCEPT SELECT key,name_rank FROM ("+whole.SQL+")))",
					slices.Concat(whole.Args, whole.CountArgs, whole.CountArgs, whole.Args)...).Scan(&differ); err != nil || differ != 0 {
					t.Fatalf("%q in %d: %d items differ when counted, %v", query, library, differ, err)
				}
				if levels == nil && len(want) < 500 {
					t.Fatalf("%q in %d finds only %d items", query, library, len(want))
				}
				for _, best := range []int{1, 31, 150, 400} {
					got, ok := read(best)
					if !ok {
						continue
					}
					answered[query]++
					if len(got) < min(best, len(want)) {
						t.Fatalf("%q in %d, best %d: %d of %d rows", query, library, best, len(got), len(want))
					}
					n := min(best, len(want))
					if !slices.Equal(got[:n], want[:n]) {
						for i := range n {
							if got[i] != want[i] {
								t.Fatalf("%q in %d levels %v, best %d, row %d: %+v, want %+v", query, library, levels, best, i, got[i], want[i])
							}
						}
					}
				}
			}
		}
	}
	for _, query := range []string{"the", "The"} {
		if answered[query] < 16 {
			t.Errorf("%q was read whole: %v", query, answered)
		}
	}
	if answered["the song"]+answered["song"] != 0 {
		t.Errorf("a longer query was cut: %v", answered)
	}
}
