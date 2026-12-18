package catalog

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestRankedRootsApplyEligibilityBeforeCut(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	titles := []core.Title{
		{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Future", Released: c.now().Add(24 * time.Hour), SearchScore: 0.99},
		{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Less popular", Released: c.now().Add(-24 * time.Hour), SearchScore: 0.90, Popularity: 10},
		{Key: core.MovieKey(3), Type: core.TypeMovie, Title: "More popular", Released: c.now().Add(-24 * time.Hour), SearchScore: 0.90, Popularity: 25},
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{browsable: true, detail: true}); err != nil {
		t.Fatal(err)
	}
	keys := make([]core.RatingKey, len(titles))
	scores := make(map[core.RatingKey]float64, len(titles))
	for i, title := range titles {
		keys[i] = title.Key
		scores[title.Key] = title.SearchScore
	}
	got, err := c.readRankedRoots(ctx, "", keys, scores, nil, 1)
	if err != nil || len(got) != 1 || got[0].Key != titles[2].Key || got[0].SearchScore != titles[2].SearchScore {
		t.Fatalf("wanted the most popular eligible result, got %v, error %v", got, err)
	}
	got, err = c.readRankedRoots(core.WithExplicitSearch(ctx), "exact", keys, scores, map[core.RatingKey]string{keys[0]: "exact", keys[1]: "exact"}, 1)
	if err != nil || len(got) != 1 || got[0].Key != titles[1].Key {
		t.Fatalf("wanted the exact eligible result, got %v, error %v", got, err)
	}
}

func TestStoredSearchPageCountsAdmittedAndLiveKeys(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	first := core.Title{Key: core.MovieKey(21), Type: core.TypeMovie, Title: "Tagged", Released: c.now().Add(-time.Hour)}
	hidden := core.Title{Key: core.MovieKey(22), Type: core.TypeMovie, Title: "Tagged", Released: first.Released}
	tail := core.Title{Key: core.MovieKey(23), Type: core.TypeMovie, Title: "Tagged Too", Released: first.Released, SearchScore: 0.75}
	duplicate := first
	duplicate.SearchScore = 0.85
	if err := c.upsertMany(ctx, []core.Title{first, hidden}, upsertOpts{browsable: true, detail: true}); err != nil {
		t.Fatal(err)
	}
	keys := []core.TitleSearchKey{
		{Key: first.Key, Score: 1.0, NameRank: core.ExactTitleName},
		{Key: hidden.Key, Score: 1.0, NameRank: core.ExactTitleName},
	}
	filter := core.Filter{Type: core.TypeMovie, ExcludeKeys: []core.RatingKey{hidden.Key}}
	page, err := c.readSearchRootPage(ctx, "Tagged", keys, []core.Title{duplicate, tail}, []core.Filter{filter}, nil, core.SearchPageOrder{}, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 2 || page.ExactTitlePrefix != 1 || len(page.Items) != 1 || page.Items[0].Key != tail.Key {
		t.Fatalf("page = %+v, want only the live-only key at the second position", page)
	}
}

func TestCanonicalSearchCountsInBatchExternalIDsAndClampsLimit(t *testing.T) {
	c := newChunkTestCatalog(t)
	candidates := []core.Title{
		{Key: core.PluginKey(31), Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt9999999"}},
		{Key: core.PluginKey(32), Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt9999999"}},
	}
	page, err := c.ReadCanonicalSearchPage(t.Context(), "name", candidates, 20, 0, -1)
	if err != nil || page.Total != 1 || len(page.Items) != 0 {
		t.Fatalf("page = %+v, error = %v, want one identity and no returned rows", page, err)
	}
}
