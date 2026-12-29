package pluginitems

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The first page of a plugin library tells how many titles the list has, also for a
// viewer with limits and with a filter, and the next page says the same. An app lays out
// its list by that number: 1,025 cut the list short, and the size of the whole library
// left empty places at its end.
func TestAPluginListTellsItsExactTotalAtOnce(t *testing.T) {
	// A list with limits is counted again each minute, so the minute must not turn
	// between two of its pages.
	now := time.Now()
	opts := Options{Now: func() time.Time { return now }}
	for name, open := range map[string]func(t *testing.T) *Service{
		"one connection": func(t *testing.T) *Service { s, _ := openTestService(t, opts); return s },
		"file": func(t *testing.T) *Service {
			db, err := store.Open(t.Context(), t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			s, err := New(t.Context(), db, opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(s.Close)
			return s
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := open(t)
			s.itemTotals.Patience, s.itemTotals.Rest = 10*time.Minute, time.Nanosecond
			const pluginID, libraryID = "test.many-books", 71
			decl := sampleBookDecl()
			decl.Levels = decl.Levels[1:]
			if _, err := s.UpsertKind(t.Context(), pluginID, libraryID, decl, false); err != nil {
				t.Fatal(err)
			}
			add := func(from, to int) {
				t.Helper()
				for from < to {
					var items []core.KindItem
					for ; from < to && len(items) < 500; from++ {
						format, tag := "epub", "Paper"
						if from%5 >= 2 {
							format = "pdf"
						}
						if from%4 == 3 {
							tag = "Screen"
						}
						items = append(items, core.KindItem{ID: fmt.Sprint("b", from), Level: "book", Title: fmt.Sprintf("Book %05d", from), Year: 1900 + from%100, Playable: true,
							Fields: map[string]json.RawMessage{"format": rawJSON(t, format), "tags": rawJSON(t, []string{tag})}})
					}
					if _, err := s.UpsertItems(t.Context(), pluginID, decl.Key, items); err != nil {
						t.Fatal(err)
					}
				}
			}
			add(0, 5000)
			limits, err := s.CompilePolicy(t.Context(), libraryID, []core.LibraryExclusion{{Action: "hide", MediaType: "mixed", Match: "all",
				Rules: []core.CollectionRule{{Field: "browse:format", Op: "is", Value: json.RawMessage(`"pdf"`)}}}}, "show")
			if err != nil {
				t.Fatal(err)
			}
			anybody := core.WithBoundedItemTotals(core.WithCatalogViewer(t.Context(), &core.User{ID: 9}))
			owner := core.WithFirstPageItemTotal(anybody)
			plain := BrowseQuery{LibraryID: libraryID, Level: "book", Sort: "title", Limit: 50}
			limited, filtered := plain, plain
			limited.Policy = limits
			filtered.Facets = map[string][]string{"tags": {"Paper"}}
			both := filtered
			both.Policy = limits
			total := func(ctx context.Context, q BrowseQuery, offset, items int) (int, bool) {
				t.Helper()
				q.Offset = offset
				page, err := s.Browse(ctx, q)
				if err != nil || len(page.Items) != items {
					t.Fatalf("%d titles at %d, want %d, %v", len(page.Items), offset, items, err)
				}
				return page.Total, page.TotalExact
			}
			for _, tc := range []struct {
				name string
				ctx  context.Context
				q    BrowseQuery
				want int
			}{
				{"no limit", anybody, plain, 5000},
				{"limits", anybody, limited, 2000},
				{"filter", anybody, filtered, 3750},
				{"filter, an app that keeps the first number", owner, filtered, 3750},
				{"limits and filter", anybody, both, 1500},
			} {
				for _, offset := range []int{0, 50, tc.want - 50} {
					if n, exact := total(tc.ctx, tc.q, offset, 50); n != tc.want || !exact {
						t.Errorf("%s: the page at %d says %d (%t), want %d", tc.name, offset, n, exact, tc.want)
					}
				}
			}

			// The known total is told at once after more books came, and counted
			// again behind the page.
			add(5000, 5100)
			for n := 0; n != 1530; {
				var exact bool
				if n, exact = total(anybody, both, 0, 50); n != 1500 && n != 1530 || n == 1500 && exact {
					t.Fatalf("after more books: %d (%t), want 1500 or 1530", n, exact)
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
}
