package pluginitems

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The SQL permutation and its Go form must agree: a cursor holds only the
// key, and its place in the order is computed here.
func TestShuffleRankMatchesSQL(t *testing.T) {
	_, db := openTestService(t, Options{})
	for _, key := range []int64{1, 2, 77, 2147483646, 2147483647, 9000000001} {
		var got int64
		if err := db.QueryRowContext(t.Context(), "SELECT "+core.ShuffleRankSQL("k.v")+" FROM (SELECT CAST(? AS BIGINT) AS v) k", key).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if want := core.ShuffleRank(key); got != want {
			t.Fatalf("rank of %d = %d in SQL, %d in Go", key, got, want)
		}
	}
}

func TestShuffleReadyFollowsItsMigration(t *testing.T) {
	s, db := openTestService(t, Options{})
	if _, err := db.ExecContext(t.Context(), "DELETE FROM schema_migrations WHERE component=?", shuffleOrderComponent); err != nil {
		t.Fatal(err)
	}
	if s.ShuffleReady(t.Context()) {
		t.Fatal("ready before the index is built")
	}
	if _, err := db.ExecContext(t.Context(), "INSERT INTO schema_migrations(component,version) VALUES (?,1)", shuffleOrderComponent); err != nil {
		t.Fatal(err)
	}
	if !s.ShuffleReady(t.Context()) {
		t.Fatal("not ready once the index is built")
	}
}

func TestShuffledBrowseListsEveryItemOnce(t *testing.T) {
	ctx := context.Background()
	s, db := openTestService(t, Options{DisableWriteChunkBudget: true})
	const library core.LibraryID = 91
	const plugin = "review.shuffle"
	decl := sampleBookDecl()
	decl.Levels = decl.Levels[1:]
	if _, err := s.UpsertKind(ctx, plugin, library, decl, false); err != nil {
		t.Fatal(err)
	}
	const n = 60
	var items []core.KindItem
	var all, pdfs []string
	for i := range n {
		id, format := fmt.Sprintf("b%02d", i), "epub"
		if i%3 == 0 {
			format = "pdf"
			pdfs = append(pdfs, id)
		}
		all = append(all, id)
		items = append(items, core.KindItem{ID: id, Level: "book", Title: id, Fields: map[string]json.RawMessage{"format": rawJSON(t, format)}})
	}
	if _, err := s.UpsertItems(ctx, plugin, decl.Key, items); err != nil {
		t.Fatal(err)
	}
	ids := func(page []core.KindItem) (out []string) {
		for _, item := range page {
			out = append(out, item.ID)
		}
		return out
	}
	orders := map[string]bool{}
	up, down := false, false
	for seed := range int64(12) {
		if _, desc := core.ShuffleStart(seed, false); desc {
			down = true
		} else {
			up = true
		}
		for _, tc := range []struct {
			name string
			q    BrowseQuery
			want []string
		}{
			{"level", BrowseQuery{Level: "book"}, all},
			{"any level", BrowseQuery{AnyLevel: true}, all},
			{"root", BrowseQuery{}, all},
			{"filtered", BrowseQuery{Level: "book", Facets: map[string][]string{"format": {"pdf"}}}, pdfs},
		} {
			q := tc.q
			q.LibraryID, q.Sort, q.Limit = library, string(core.ShuffleSort(seed)), 7
			var got []string
			for range n {
				page, err := s.Browse(ctx, q)
				if err != nil {
					t.Fatalf("seed %d %s: %v", seed, tc.name, err)
				}
				if page.Total != len(tc.want) {
					t.Fatalf("seed %d %s: total %d, want %d", seed, tc.name, page.Total, len(tc.want))
				}
				got = append(got, ids(page.Items)...)
				if q.Cursor = page.NextCursor; q.Cursor == "" {
					break
				}
			}
			if sorted := slices.Sorted(slices.Values(got)); !slices.Equal(sorted, tc.want) {
				t.Fatalf("seed %d %s: pages list %v, want each of %v once", seed, tc.name, got, tc.want)
			}
			if tc.name == "level" {
				orders[fmt.Sprint(got[:7])] = true
			}

			// A jump lands where paging would, from the start and from a page.
			q.Cursor = ""
			first, err := s.Browse(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			for _, from := range []struct {
				cursor string
				at     int
			}{{"", 0}, {first.NextCursor, 7}} {
				q.Cursor = from.cursor
				for jump := 1; from.at+jump <= len(got)+2; jump++ {
					next, skipped, ok, err := s.SkipBrowse(ctx, q, jump)
					if err != nil || !ok {
						t.Fatalf("seed %d %s: skip %d from %d: ok %v, %v", seed, tc.name, jump, from.at, ok, err)
					}
					at := from.at + jump
					if at >= len(got) {
						if next != "" || from.at+skipped != len(got) {
							t.Fatalf("seed %d %s: skip %d from %d of %d = %q, %d", seed, tc.name, jump, from.at, len(got), next, skipped)
						}
						continue
					}
					jq := q
					jq.Cursor = next
					page, err := s.Browse(ctx, jq)
					if err != nil || skipped != jump || !slices.Equal(ids(page.Items), got[at:min(at+7, len(got))]) {
						t.Fatalf("seed %d %s: page at %d = %v (skipped %d, %v), want %v", seed, tc.name, at, ids(page.Items), skipped, err, got[at:min(at+7, len(got))])
					}
				}
			}

			q.Cursor, q.Offset = "", 9
			jumped, err := s.Browse(ctx, q)
			if err != nil || !slices.Equal(ids(jumped.Items), got[9:min(16, len(got))]) {
				t.Fatalf("seed %d %s: offset page = %v, %v, want %v", seed, tc.name, ids(jumped.Items), err, got[9:min(16, len(got))])
			}
		}
	}
	if !up || !down || len(orders) < 10 {
		t.Fatalf("12 seeds gave %d first pages, up %v down %v", len(orders), up, down)
	}

	// Another shuffle's cursor names a place in another order.
	q := BrowseQuery{LibraryID: library, Level: "book", Sort: string(core.ShuffleSort(1)), Limit: 7}
	page, err := s.Browse(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	q.Sort, q.Cursor = string(core.ShuffleSort(2)), page.NextCursor
	if _, err := s.Browse(ctx, q); err == nil {
		t.Fatal("a cursor of another shuffle was accepted")
	}

	if store.DialectOf(db) != store.SQLite {
		return
	}
	for _, seed := range []int64{1, 2, 3, 4} {
		shuffle, _ := parseShuffleSort(BrowseQuery{Sort: string(core.ShuffleSort(seed))})
		plan := shufflePlan(browseQueryPlan{keyIndex: "x", baseWhere: "i.library_id = ? AND i.level = ?", baseArgs: []any{91, "book"}})
		for _, after := range []browseCursor{{}, {ItemRef: "x", IntVal: 5}} {
			for _, span := range shuffle.ranges(plan, after) {
				order := core.ShuffleRankSQL("i.seq") + ", i.seq"
				if shuffle.desc {
					order = core.ShuffleRankSQL("i.seq") + " DESC, i.seq DESC"
				}
				query, args := plan.pageSQLAndArgs(false, "i.item_ref", span.where, span.args, order, 8)
				if got := explainSQLitePlan(t, ctx, db, query, args...); !strings.Contains(got, shuffleOrderIndex+" (library_id=? AND <expr>") || strings.Contains(got, "TEMP B-TREE") {
					t.Fatalf("expected a seek in the shuffled order: %s", got)
				}
			}
		}
	}
}
