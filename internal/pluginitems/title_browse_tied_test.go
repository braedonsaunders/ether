package pluginitems

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

// One import can give a whole plugin library the same date, and a plugin can
// give none of its items a popularity. "Recently added" and "most popular"
// over all libraries must then read a page and not sort the library.
func TestTitleUnionReadsTiedPluginItemsByKey(t *testing.T) {
	ctx := t.Context()
	items, db := openTestService(t, Options{DisableWriteChunkBudget: true})
	c, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	const pluginID = "community.tied"
	const libraryID core.LibraryID = 44
	const total = 60
	decl := plugins.MediaKindMeta{
		Key: "film", Label: "Films",
		Library: plugins.KindLibraryDecl{Name: "Films"},
		Levels:  []plugins.KindLevel{{Key: "film", Label: "Film", Playable: true}},
		Fields:  []plugins.KindField{{Key: "popularity", Type: "float", Label: "Popularity"}},
		Sync:    plugins.KindSyncDecl{Mode: plugins.KindSyncPull},
	}
	if _, err := items.UpsertKind(ctx, pluginID, libraryID, decl, false); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		value func(i int) int // 0 is no value
	}{
		{"one value for all", func(int) int { return 1_700_000_000 }},
		{"no value at all", func(int) int { return 0 }},
		{"groups and no value", func(i int) int { return []int{0, 7, 9, 9, 3, 0}[i%6] * 1000 }},
		{"every value once", func(i int) int { return 5000 + i*7%total }},
	} {
		batch := make([]core.KindItem, total)
		for i := range batch {
			batch[i] = core.KindItem{ID: fmt.Sprint(i), Level: "film", Playable: true, Title: fmt.Sprintf("Film %05d", i)}
			if v := tc.value(i); v != 0 {
				batch[i].Fields = map[string]json.RawMessage{"popularity": json.RawMessage(fmt.Sprint(v))}
			}
		}
		if _, err := items.UpsertItems(ctx, pluginID, decl.Key, batch); err != nil {
			t.Fatal(err)
		}
		type row struct {
			key   core.RatingKey
			value int
		}
		want := make([]row, total)
		for i := range batch {
			ref := core.NewItemRef(pluginID, decl.Key, fmt.Sprint(i))
			stored, err := items.GetByRefs(ctx, []core.ItemRef{ref})
			if err != nil {
				t.Fatal(err)
			}
			want[i] = row{stored[ref].Item.Key, tc.value(i)}
			if _, err := db.ExecContext(ctx, "UPDATE plugin_items SET added_at=? WHERE item_ref=?", tc.value(i), string(ref)); err != nil {
				t.Fatal(err)
			}
		}
		slices.SortFunc(want, func(a, b row) int {
			if a.value != b.value {
				return b.value - a.value
			}
			return int(a.key - b.key)
		})
		for _, sort := range []core.SortOrder{core.SortAdded, core.SortPopularity} {
			for offset := 0; offset <= total; offset += 7 {
				req, stats := store.WithQueryStats(ctx)
				rank, err := items.TitleBrowseRank(req, BrowseQuery{LibraryID: libraryID, Level: decl.Key}, sort, nil, false)
				if err != nil {
					t.Fatal(err)
				}
				page, err := c.BrowseTitleUnion(req, core.BrowseQuery{Sort: sort, Desc: true, Offset: offset, Limit: 9}, nil, rank)
				if err != nil {
					t.Fatal(err)
				}
				var got, expected []core.RatingKey
				for _, item := range page.Items {
					got = append(got, item.Key)
				}
				for _, r := range want[min(offset, total):min(offset+9, total)] {
					expected = append(expected, r.key)
				}
				if !slices.Equal(got, expected) || page.Total != total {
					t.Fatalf("%s, %s from %d: got %v of %d, want %v of %d", tc.name, sort, offset, got, page.Total, expected, total)
				}
				if store.DialectOf(db) == store.Postgres {
					continue // It keeps an index in this very order.
				}
				for _, stmt := range stats.Statements() {
					if !strings.Contains(stmt.SQL, "ORDER BY sort_value") {
						continue
					}
					args := make([]any, strings.Count(stmt.SQL, "?"))
					for i := range args {
						args[i] = 1
					}
					if plan := explainSQLitePlan(t, ctx, db, stmt.SQL, args...); !strings.Contains(plan, "(library_id=? AND <expr>=?)") {
						t.Fatalf("%s, %s: titles with the same value aren't read by key: %s", tc.name, sort, plan)
					}
				}
			}
		}
	}
}

// A library with a rule finds its page by putting the rule to one item after the
// other. That read costs more than all the rest and is made once.
func TestTiedPageWalksARuleLibraryOnce(t *testing.T) {
	ctx := t.Context()
	items, db := openTestService(t, Options{DisableWriteChunkBudget: true})
	if store.DialectOf(db) == store.Postgres {
		t.Skip("It keeps an index in this very order.")
	}
	c, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	const pluginID = "community.ruled"
	const libraryID core.LibraryID = 45
	const total = 3000
	decl := plugins.MediaKindMeta{
		Key: "film", Label: "Films",
		Library: plugins.KindLibraryDecl{Name: "Films"},
		Levels:  []plugins.KindLevel{{Key: "film", Label: "Film", Playable: true}},
		Sync:    plugins.KindSyncDecl{Mode: plugins.KindSyncPull},
	}
	if _, err := items.UpsertKind(ctx, pluginID, libraryID, decl, false); err != nil {
		t.Fatal(err)
	}
	batch := make([]core.KindItem, total)
	for i := range batch {
		batch[i] = core.KindItem{ID: fmt.Sprint(i), Level: "film", Playable: true, Title: fmt.Sprintf("Film %05d", i)}
	}
	for chunk := range slices.Chunk(batch, 500) {
		if _, err := items.UpsertItems(ctx, pluginID, decl.Key, chunk); err != nil {
			t.Fatal(err)
		}
	}
	// Ten items came with each import.
	if _, err := db.ExecContext(ctx, "UPDATE plugin_items SET added_at=1700000000+seq/10"); err != nil {
		t.Fatal(err)
	}
	rank, err := items.TitleBrowseRank(ctx, BrowseQuery{LibraryID: libraryID, Level: decl.Key}, core.SortAdded, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	// One item in a hundred passes, after a question of its own.
	rule := " AND EXISTS (SELECT 1 FROM plugin_items probe WHERE probe.item_ref=i.item_ref AND probe.seq%100=7 LIMIT 1 OFFSET 0)"
	rank.SQL, rank.MembershipSQL = rank.SQL+rule, rank.MembershipSQL+rule
	rank.CountSQL, rank.CountArgs = "", nil
	store.CaptureStatementArgs(true)
	defer store.CaptureStatementArgs(false)
	req, stats := store.WithQueryStats(ctx)
	page, err := c.BrowseTitleUnion(req, core.BrowseQuery{Sort: core.SortAdded, Desc: true, Limit: 10, NoTotal: true}, nil, rank)
	if err != nil || len(page.Items) != 10 {
		t.Fatalf("%d items: %v", len(page.Items), err)
	}
	once, err := store.SQLiteStatementSteps(ctx, db, "SELECT * FROM ("+rank.SQL+") ORDER BY sort_value DESC NULLS LAST LIMIT 10", rank.Args)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range stats.Statements() {
		if !strings.Contains(stmt.SQL, "ORDER BY sort_value") {
			continue
		}
		steps, err := store.SQLiteStatementSteps(ctx, db, stmt.SQL, stmt.Args[0])
		if err != nil {
			t.Fatal(err)
		}
		if steps > once+once/2 {
			t.Fatalf("%d steps for a page that one walk gives in %d", steps, once)
		}
	}
}
