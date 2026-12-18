package catalog

import (
	"context"
	"errors"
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
	page, err := c.readSearchRootPage(ctx, "Tagged", keys, []core.Title{duplicate, tail}, []core.Filter{filter}, nil, core.SearchPageOrder{}, 1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 2 || page.ExactTitlePrefix != 1 || len(page.Items) != 1 || page.Items[0].Key != tail.Key {
		t.Fatalf("page = %+v, want only the live-only key at the second position", page)
	}
	count, err := c.readSearchRootPage(ctx, "Tagged", keys, []core.Title{duplicate, tail}, []core.Filter{filter}, nil, core.SearchPageOrder{}, 0, 0, nil)
	if err != nil || count.Total != page.Total || count.ExactTitlePrefix != page.ExactTitlePrefix || count.Named != page.Named || len(count.Items) != 0 {
		t.Fatalf("count-only page = %+v, %v; expected the same total and name evidence as %+v", count, err, page)
	}
}

func TestCanonicalSearchCountsInBatchExternalIDsAndClampsLimit(t *testing.T) {
	c := newChunkTestCatalog(t)
	candidates := []core.Title{
		{Key: core.PluginKey(31), Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt9999999"}},
		{Key: core.PluginKey(32), Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt9999999"}},
	}
	page, err := c.readSearchRootPage(t.Context(), "name", nil, candidates, nil, nil, core.SearchPageOrder{}, 0, -1, nil)
	if err != nil || page.Total != 1 || len(page.Items) != 0 {
		t.Fatalf("page = %+v, error = %v, want one identity and no returned rows", page, err)
	}
}

func TestStoredChildSearchSharesParentAdmissionAndSpecials(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	at := c.now().Add(-72 * time.Hour)
	show := core.ShowKey(98)
	episode := core.EpisodeKey(98, 1, 1)
	special := core.EpisodeKey(98, 0, 1)
	if err := c.upsertMany(ctx, []core.Title{
		{Key: show, Type: core.TypeShow, Title: "Test Series", Released: at},
		{Key: episode, ShowKey: show, Type: core.TypeEpisode, Title: "Original", EnglishTitle: "Fixture English", Season: 1, Episode: 1, Released: at},
		{Key: special, ShowKey: show, Type: core.TypeEpisode, Title: "Special", Season: 0, Episode: 1, Released: at},
	}, upsertOpts{browsable: true, detail: true}); err != nil {
		t.Fatal(err)
	}
	lexicon, err := c.loadChildSearchLexicon(ctx)
	if err != nil {
		t.Fatal(err)
	}
	names := lexicon.search("Fixture English", []core.MediaType{core.TypeEpisode}, false, nil, false)
	if len(names) != 1 || names[0].Key != episode || names[0].NameRank != core.ExactTitleName {
		t.Fatalf("English name keys = %v, want %v as an exact result", names, episode)
	}
	keys := append(names, core.TitleSearchKey{Key: special, Score: 1})
	filter := core.Filter{Type: core.TypeEpisode, SearchRegularEpisodes: true}
	page, err := c.readSearchRootPage(ctx, "Fixture English", keys, nil, []core.Filter{filter}, nil, core.SearchPageOrder{}, 0, 0, nil)
	if err != nil || page.Total != 1 {
		t.Fatalf("regular episodes = %+v, %v; want one", page, err)
	}
	filter.ExcludeKeys = []core.RatingKey{show}
	page, err = c.readSearchRootPage(ctx, "Fixture English", keys, nil, []core.Filter{filter}, nil, core.SearchPageOrder{}, 0, 0, nil)
	if err != nil || page.Total != 0 {
		t.Fatalf("episodes of excluded show = %+v, %v; want zero", page, err)
	}
}

func TestStoredPluginSearchCountsAnItemOnceAcrossLibraries(t *testing.T) {
	c := newChunkTestCatalog(t)
	key := core.PluginKey(30)
	source := func(score float64) core.StoredPluginSearchRank {
		return core.StoredPluginSearchRank{
			SQL:  "SELECT CAST(? AS BIGINT) AS key,2 AS name_rank,CAST(? AS DOUBLE PRECISION) AS score,0.0 AS popularity",
			Args: []any{key, score},
		}
	}
	page, err := c.readSearchRootPage(t.Context(), "Fixture", nil, nil, nil,
		[]core.StoredPluginSearchRank{source(0.6), source(0.8)}, core.SearchPageOrder{}, 0, 2, nil)
	if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].Key != key || page.Items[0].SearchScore != 0.8 {
		t.Fatalf("page = %+v, error = %v, want the plugin key once at its higher rank", page, err)
	}
}

func TestStoredLexicalKeysFindOwnedSubstrings(t *testing.T) {
	c := newChunkTestCatalog(t)
	key := core.MovieKey(121)
	if err := c.upsertMany(t.Context(), []core.Title{{Key: key, Title: "機動戦士ガンダム", Type: core.TypeMovie}},
		upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	types := []core.MediaType{core.TypeMovie}
	unscoped, err := c.readStoredLexemeRanks(t.Context(), "戦士", types, UnmatchedTitleName, 20)
	if err != nil || len(unscoped) != 0 {
		t.Fatalf("unscoped search returned %v, error %v", unscoped, err)
	}
	scoped, err := c.readStoredLexemeRanks(core.WithScopedSearch(t.Context()), "戦士", types, UnmatchedTitleName, 20)
	if err != nil || len(scoped) != 1 || scoped[0].Key != key {
		t.Fatalf("scoped substring returned %v, error %v; want %v", scoped, err, key)
	}
}

func TestStoredSearchSortsBeforePaging(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	var titles []core.Title
	var keys []core.TitleSearchKey
	for i, rating := range []string{"", "R", "G", "PG-13", "PG"} {
		key := core.MovieKey(int64(i + 135))
		titles = append(titles, core.Title{
			Key: key, Type: core.TypeMovie, Title: "Fixture", ContentRating: rating, Released: c.now().Add(-time.Hour),
		})
		keys = append(keys, core.TitleSearchKey{Key: key, Score: 1})
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	filter := []core.Filter{{Type: core.TypeMovie}}
	read := func(sort core.SortOrder, offset, limit int) core.CanonicalSearchPage {
		t.Helper()
		page, err := c.readSearchRootPage(ctx, "Fixture", keys, nil, filter, nil, core.SearchPageOrder{Sort: sort}, offset, limit, nil)
		if err != nil || page.Total != len(keys) || len(page.Items) != limit {
			t.Fatalf("%s page = %+v, error = %v", sort, page, err)
		}
		return page
	}
	youngest := read(core.SortContentRating, 0, 1)
	if youngest.Items[0].Key != titles[2].Key {
		t.Fatalf("youngest rating = %v, want %v", youngest.Items[0].Key, titles[2].Key)
	}
	all := read(core.SortRandom, 0, len(keys))
	for i, expected := range all.Items {
		page := read(core.SortRandom, i, 1)
		if page.Items[0].Key != expected.Key {
			t.Fatalf("random page %d = %v, want %v", i, page.Items[0].Key, expected.Key)
		}
	}
}

func TestStoredSearchAnchorUsesAdmittedOrderIncludingLiveHits(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	released := c.now().Add(-time.Hour)
	first := core.Title{Key: core.MovieKey(161), Type: core.TypeMovie, Title: "Fixture A", Released: released}
	hidden := core.Title{Key: core.MovieKey(162), Type: core.TypeMovie, Title: "Fixture B", Released: released}
	last := core.Title{Key: core.MovieKey(164), Type: core.TypeMovie, Title: "Fixture D", Released: released}
	if err := c.upsertMany(ctx, []core.Title{first, hidden, last}, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	keys := []core.TitleSearchKey{{Key: first.Key, Score: 0.9}, {Key: hidden.Key, Score: 0.9}, {Key: last.Key, Score: 0.9}}
	live := []core.Title{{Key: core.MovieKey(163), Type: core.TypeMovie, Title: "Fixture C", Released: released, SearchScore: 0.9}}
	filters := []core.Filter{{Type: core.TypeMovie, ExcludeKeys: []core.RatingKey{hidden.Key}}}
	order := core.SearchPageOrder{Sort: core.SortKey, AdjacentTo: live[0].Key}
	page, err := c.readSearchRootPage(ctx, "Fixture", keys, live, filters, nil, order, 0, 3, nil)
	if err != nil || page.Total != 3 || len(page.Items) != 3 ||
		page.Items[0].Key != first.Key || page.Items[1].Key != live[0].Key || page.Items[2].Key != last.Key {
		t.Fatalf("anchored page = %+v, %v; want the live anchor between the two admitted titles", page, err)
	}
	order.AdjacentTo = 0
	order.StartAt = hidden.Key
	_, err = c.readSearchRootPage(ctx, "Fixture", keys, live, filters, nil, order, 0, 1, nil)
	if !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("hidden anchor error = %v, want %v", err, core.ErrNotFound)
	}
}

func TestStoredSearchKeepsLeadingResultsAcrossPagesAndCount(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	stored := core.Title{Key: core.MovieKey(181), Type: core.TypeMovie, Title: "First", Released: c.now().Add(-time.Hour)}
	other := core.Title{Key: core.MovieKey(182), Type: core.TypeMovie, Title: "Second", Released: stored.Released}
	if err := c.upsertMany(ctx, []core.Title{stored, other}, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	keys := []core.TitleSearchKey{{Key: stored.Key, Score: 0.4}, {Key: other.Key, Score: 0.3}}
	leading := func(_ context.Context, named bool, total int) ([]core.Title, error) {
		if named || total != 2 {
			t.Fatalf("keyword confidence = %v, total = %d", named, total)
		}
		return []core.Title{other}, nil
	}
	for i, expected := range []core.RatingKey{other.Key, stored.Key} {
		page, err := c.readSearchRootPage(ctx, "a descriptive phrase", keys, nil, []core.Filter{{Type: core.TypeMovie}},
			nil, core.SearchPageOrder{}, i, 1, leading)
		if err != nil || page.Total != 2 || len(page.Items) != 1 || page.Items[0].Key != expected {
			t.Fatalf("page %d = %+v, %v; want key %v and total 2", i, page, err, expected)
		}
	}
	page, err := c.readSearchRootPage(ctx, "a descriptive phrase", keys, nil, []core.Filter{{Type: core.TypeMovie}},
		nil, core.SearchPageOrder{}, 0, 0, leading)
	if err != nil || page.Total != 2 || len(page.Items) != 0 {
		t.Fatalf("count = %+v, %v; want total 2 without items", page, err)
	}
}

func TestStoredPostingShortQueriesAndRename(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	alphabet := core.MovieKey(12300)
	matrix := core.MovieKey(12301)
	banana := core.MovieKey(12302)
	put := func(titles ...core.Title) {
		t.Helper()
		if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
			t.Fatal(err)
		}
	}
	put(
		core.Title{Key: alphabet, Type: core.TypeMovie, Title: "Alphabet"},
		core.Title{Key: matrix, Type: core.TypeMovie, Title: "The Matrix"},
		core.Title{Key: banana, Type: core.TypeMovie, Title: "Banana"},
	)
	types := []core.MediaType{core.TypeMovie}
	hits, err := c.readStoredLexemeRanks(ctx, "a", types, UnmatchedTitleName, 10)
	if err != nil || len(hits) != 1 || hits[0].Key != alphabet {
		t.Fatalf("short prefix returned %v, error %v", hits, err)
	}
	hits, err = c.readStoredLexemeRanks(ctx, "the matrix", types, ExactTitleName, 10)
	if err != nil || len(hits) != 1 || hits[0].Key != matrix {
		t.Fatalf("exact name returned %v, error %v", hits, err)
	}
	put(core.Title{Key: alphabet, Type: core.TypeMovie, Title: "Primer"})
	counts, err := c.storedPostingFrequencies(ctx, []string{"w:a", "w:p"})
	if err != nil || counts["w:a"] != 0 || counts["w:p"] != 1 {
		t.Fatalf("posting frequencies after rename = %v, error %v", counts, err)
	}
}

func TestStoredSearchUsesFrequencyOnlyWhenTheScopeAdmitsEveryPosting(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	first, second := core.MovieKey(12310), core.MovieKey(12311)
	released := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := c.upsertMany(ctx, []core.Title{
		{Key: first, Title: "Alpha", Type: core.TypeMovie, Released: released},
		{Key: second, Title: "Project Alpha", Type: core.TypeMovie, Released: released},
		{Key: core.MovieKey(12312), Title: "Zeta", Type: core.TypeMovie, Released: released},
	}, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	types := []core.MediaType{core.TypeMovie}
	parsed := parseSearchQuery("alpha")
	arms, err := c.storedPostingArms(ctx, parsed, types, false, false)
	if err != nil {
		t.Fatal(err)
	}
	countArms := consolidateSingleTermPostings(parsed, arms)
	scope := []core.Filter{{Type: core.TypeMovie}}
	var count core.CanonicalSearchPage
	frequency, err := c.readStoredFrequencyTotal(ctx, countArms, nil, scope, &count)
	if err != nil || frequency.coverage != "s:alpha" || count.Total != 2 || count.ExactTitlePrefix != 1 {
		t.Fatalf("unrestricted scope: frequency = %+v, count = %+v, error = %v", frequency, count, err)
	}
	scope[0].ExcludeKeys = []core.RatingKey{first}
	frequency, err = c.readStoredFrequencyTotal(ctx, countArms, nil, scope, &count)
	if err != nil || frequency.coverage != "" {
		t.Fatalf("restricted scope should count admitted postings: frequency = %+v, error = %v", frequency, err)
	}
	page, _, err := c.StoredRootSearchPage(core.WithSearchLocalOnly(ctx), "alpha", types, scope, core.SearchPageOrder{}, 0, 10, nil, nil, nil, nil)
	if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].Key != second {
		t.Fatalf("restricted page = %+v, error = %v", page, err)
	}
}

func TestStoredFrequencyAppliesAliasAndReleaseTransitions(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	released, future, undated := core.MovieKey(12320), core.MovieKey(12321), core.MovieKey(12322)
	if err := c.upsertMany(ctx, []core.Title{
		{Key: released, Title: "Orchid", Type: core.TypeMovie, Released: now.Add(-time.Hour)},
		{Key: future, Title: "Orchid", Type: core.TypeMovie, Released: now.Add(time.Hour)},
		{Key: undated, Title: "Orchid", Type: core.TypeMovie},
	}, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	types := []core.MediaType{core.TypeMovie}
	query := parseSearchQuery("orchid")
	arms, err := c.storedPostingArms(ctx, query, types, false, false)
	if err != nil {
		t.Fatal(err)
	}
	arms = consolidateSingleTermPostings(query, arms)
	check := func(want int) {
		t.Helper()
		var page core.CanonicalSearchPage
		frequency, err := c.readStoredFrequencyTotal(ctx, arms, nil, []core.Filter{{Type: core.TypeMovie}}, &page)
		if err != nil || frequency.coverage == "" || page.Total != want || page.ExactTitlePrefix != want {
			t.Fatalf("frequency = %+v, page = %+v, error = %v; want %d admitted titles", frequency, page, err, want)
		}
	}
	check(1)
	c.SetNow(func() time.Time { return now.Add(2 * time.Hour) })
	check(2)
	if _, err := c.db.ExecContext(ctx, "INSERT INTO catalog_identity_alias(old_key,canonical_key) VALUES(?,?)", released, future); err != nil {
		t.Fatal(err)
	}
	check(1)
}
