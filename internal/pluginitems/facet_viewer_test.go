package pluginitems

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestFacetShare(t *testing.T) {
	for _, tc := range []struct {
		counts []int
		budget int
		want   int
	}{{[]int{5}, 10, 5}, {[]int{100}, 10, 10}, {[]int{100, 100}, 10, 5}, {[]int{2, 100, 100}, 12, 5}, {[]int{100, 1, 1}, 12, 10}, {[]int{9, 9, 9}, 2, 1}} {
		if got := facetShare(tc.counts, tc.budget); got != tc.want {
			t.Errorf("%v of %d: %d each, want %d", tc.counts, tc.budget, got, tc.want)
		}
	}
}

// In a library too large to look at all of it, a viewer with rules never reads of what they
// may not see; a value that is all hidden takes nothing from the others; and the same filter
// has the same values each time.
func TestLimitedFacetOfALargeLibrary(t *testing.T) {
	ctx := t.Context()
	s, _ := openTestService(t, Options{})
	const plugin = "community.books"
	decl := sampleBookDecl()
	decl.Levels = decl.Levels[1:]
	if _, err := s.UpsertKind(ctx, plugin, 10, decl, false); err != nil {
		t.Fatal(err)
	}
	// All of "Hidden" is of 1990, half of "Mixed", and one of the two of "Small".
	const n = smallPluginLibraryMax + 2000
	var items []core.KindItem
	for i := range n {
		tag, author, year := "Hidden", "Ada", 1990
		switch {
		case i%2 == 1:
			tag, author, year = "Mixed", "Ben", 1990+20*(i/2%2)
		case i >= n-4:
			tag, author, year = "Small", "Cy", 1990+20*(i/2%2)
		}
		items = append(items, core.KindItem{ID: fmt.Sprintf("b%05d", i), Level: "book", Title: fmt.Sprint("Book ", i), Year: year, Fields: map[string]json.RawMessage{
			"tags": json.RawMessage(fmt.Sprintf("[%q]", tag)), "author": json.RawMessage(fmt.Sprintf("[%q]", author))}})
	}
	for part := range slices.Chunk(items, MaxUpsertBatch) {
		if _, err := s.UpsertItems(ctx, plugin, "book", part); err != nil {
			t.Fatal(err)
		}
	}
	var everybody *libraryfilter.Filter
	limited := everybody.WithPluginViewerScope("i.year>?", []any{2000})
	for range 2 {
		tags, err := s.FacetBuckets(ctx, 10, "book", limited, "tags")
		if err != nil {
			t.Fatal(err)
		}
		if len(tags) != 2 || tags[0].Label != "Mixed" || !tags[0].CountLowerBound || tags[0].Count < 1000 || tags[1] != (FacetBucket{ID: "Small", Label: "Small", Count: 1}) {
			t.Errorf("tags %+v", tags)
		}
		page, err := s.FacetCollections(ctx, FacetCollectionsQuery{LibraryID: 10, Level: "book", Policy: limited, FieldKey: "tags"})
		if err != nil || len(page.Items) != 2 || page.More || page.Items[0].Count != tags[0].Count {
			t.Fatalf("collections %+v, %v", page, err)
		}
		for _, c := range page.Items {
			if c.NewestItem == nil || c.NewestItem.Year != 2010 {
				t.Errorf("%s has the picture of %+v", c.ID, c.NewestItem)
			}
		}
		for query, want := range map[string]string{"": "Ben Cy", "c": "Cy", "ada": ""} {
			people, err := s.FacetPeople(ctx, FacetPeopleQuery{LibraryID: 10, Level: "book", Policy: limited, FieldKey: "author", Query: query})
			if err != nil {
				t.Fatal(err)
			}
			var got string
			for i, p := range people.Items {
				if got += " "[:min(i, 1)] + p.Name; p.SampleItem == nil || p.SampleItem.Year != 2010 {
					t.Errorf("%s is shown by %+v", p.Name, p.SampleItem)
				}
			}
			if got != want || people.Total != len(people.Items) {
				t.Errorf("people for %q: %q of %d, want %q", query, got, people.Total, want)
			}
		}
		plays, err := s.FacetPeople(ctx, FacetPeopleQuery{LibraryID: 10, Level: "book", Policy: limited, FieldKey: "author", Order: "plays", Limit: 1})
		if err != nil || len(plays.Items) != 1 || !plays.More || plays.Total != 2 {
			t.Errorf("by plays %+v, %v", plays, err)
		}
	}
	// Everybody else has the stored counts.
	if tags, err := s.FacetBuckets(ctx, 10, "book", everybody, "tags"); err != nil || len(tags) != 3 || tags[0].Count != n/2-2 {
		t.Errorf("without limits %+v, %v", tags, err)
	}
}

// Items of other levels lie between those of a small value. When there are so many that not
// all are looked at, the count is no exact one.
func TestLimitedFacetBetweenOtherLevels(t *testing.T) {
	ctx := t.Context()
	s, _ := openTestService(t, Options{})
	const plugin = "community.books"
	if _, err := s.UpsertKind(ctx, plugin, 10, sampleBookDecl(), false); err != nil {
		t.Fatal(err)
	}
	items := []core.KindItem{{ID: "a", Level: "book", ParentID: "b0"}, {ID: "c", Level: "book", ParentID: "b0"}}
	for i := range 8 {
		items = append(items, core.KindItem{ID: fmt.Sprint("b", i), Level: "series"})
	}
	for i := range items {
		items[i].Title, items[i].Fields = items[i].ID, map[string]json.RawMessage{"tags": json.RawMessage(`["Calm"]`)}
	}
	if _, err := s.UpsertItems(ctx, plugin, "book", items); err != nil {
		t.Fatal(err)
	}
	rec, err := s.GetKindByLibrary(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	for each, want := range map[int]viewerFacetValue{1: {text: "Calm", count: 1, atLeast: true}, 2: {text: "Calm", count: 2}} {
		want.ref = string(core.NewItemRef(plugin, "book", "a"))
		values := []viewerFacetValue{{text: "Calm"}}
		r := limitedFacetRead{Service: s, rec: rec, q: viewerFacet{level: "book", field: "tags"}, pg: store.DialectOf(s.db) == store.Postgres, where: "i.year>=?", args: []any{0}, levels: 2}
		if err := r.all(ctx, values, each); err != nil || values[0] != want {
			t.Errorf("%d each: %+v, want %+v, %v", each, values[0], want, err)
		}
	}
}
