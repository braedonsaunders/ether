package catalog

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// "skazani" listed only Kazan, Kazan, Kahani and Kazan, corrections of the
// word among titles outside the library. An alternative title that holds the
// word comes before them, and gives way to a title of that name.
func TestViewerSearchPutsAliasesBeforeCorrections(t *testing.T) {
	c := storeViewerTitles(t, []core.Title{
		{Key: core.MovieKey(278), Title: "The Shawshank Redemption", AlternativeTitles: []string{"Skazani na Shawshank", "Upadek"}, VoteCount: 29000, Popularity: 57},
		{Key: core.MovieKey(14160), Title: "Up", VoteCount: 20000, Popularity: 30},
	})
	ctx := core.WithViewerSearch(core.WithExplicitSearch(core.WithSearchLocalOnly(t.Context())))
	search := func(query string, live ...core.Title) []string {
		t.Helper()
		page, _, err := c.StoredRootSearchPage(ctx, query, []core.MediaType{core.TypeMovie}, []core.Filter{{Type: core.TypeMovie}},
			core.SearchPageOrder{}, 0, 25, nil, live, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return pageTitles(page)
	}
	outside := func(id int64, title string) core.Title {
		return core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: title, SearchScore: 0.54, SearchOutside: true}
	}
	for _, q := range []string{"skazani", "skazan", "skazani na"} {
		got := search(q, outside(9001, "Kazan"), outside(9002, "Kahani"), outside(9003, "Kazan"))
		if len(got) == 0 || got[0] != "The Shawshank Redemption" {
			t.Errorf("search %q = %q, want The Shawshank Redemption first", q, got)
		}
	}
	// A little-known title outside the library that is named with the word
	// does not leave out the library's film.
	if got := search("skazani", outside(9001, "Kazan"), outside(9004, "Skazani")); !slices.Contains(got, "The Shawshank Redemption") {
		t.Errorf("search skazani = %q, want The Shawshank Redemption beside the film called Skazani", got)
	}
	if got := search("up"); !slices.Equal(got, []string{"Up"}) {
		t.Errorf("search up = %q, want Up alone", got)
	}
}
