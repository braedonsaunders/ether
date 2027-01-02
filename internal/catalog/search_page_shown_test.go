package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A film that the viewer has watched stands before the equals of the same
// actor, and only the films near the page are looked up for that.
func TestWatchedFilmOfAnActorStandsBeforeItsEquals(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	const films = 300
	var titles []core.Title
	for i := range films {
		// Eight are as good as equally well known, the others far less.
		popularity, votes := 200-float64(i)/1000, 20000
		if i >= 8 {
			popularity, votes = float64(films-i)/100, 10
		}
		titles = append(titles, core.Title{Key: core.MovieKey(int64(i + 1)), Type: core.TypeMovie, Title: fmt.Sprintf("Lake %d", i),
			Released: time.Unix(1_000_000_000, 0), Popularity: popularity, VoteCount: votes})
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	for i := range films {
		if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_credits(key,person_tmdb,name,kind) VALUES (?,42,'Orla Quint','cast')`, core.MovieKey(int64(i+1))); err != nil {
			t.Fatal(err)
		}
	}
	if ready, err := c.StoredSearchReady(ctx); err != nil || !ready {
		t.Fatalf("the search is not ready: %v", err)
	}
	watched, asked := core.MovieKey(4), 0
	viewer := core.WithSearchAffinity(core.WithSearchLocalOnly(core.WithCatalogViewer(ctx, &core.User{ID: 7})),
		func(_ context.Context, keys []core.RatingKey) map[core.RatingKey]int {
			asked += len(keys)
			return map[core.RatingKey]int{watched: core.AffinityViewer}
		})
	var inMemory []core.RatingKey
	for _, noTotal := range []bool{true, false} {
		asked = 0
		page, handled, err := c.StoredRootSearchPage(viewer, "orla quint", []core.MediaType{core.TypeMovie}, []core.Filter{{Type: core.TypeMovie}},
			core.SearchPageOrder{NoTotal: noTotal}, 0, 5, nil, nil, nil, nil)
		if err != nil || !handled || len(page.Items) != 5 {
			t.Fatalf("handled %v, %d films, %v", handled, len(page.Items), err)
		}
		var keys []core.RatingKey
		for _, title := range page.Items {
			keys = append(keys, title.Key)
		}
		if keys[0] != watched {
			t.Errorf("without a total %v: %v, want the watched film %d first", noTotal, keys, watched)
		}
		if asked == 0 || asked >= films/2 {
			t.Errorf("without a total %v: it was asked of %d films whether they are watched", noTotal, asked)
		}
		if inMemory != nil && !slices.Equal(keys, inMemory) {
			t.Errorf("with a total %v, without %v", keys, inMemory)
		}
		inMemory = keys
	}
}

// A title that has just become one for adults is not shown, whatever the search
// knew a moment ago and whatever an app wants to read of it.
func TestSearchLeavesOutATitleThatHasJustBecomeAdult(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	var ranks []rootSearchRank
	for i := range 2 {
		key := core.MovieKey(int64(i + 1))
		if err := c.upsertMany(ctx, []core.Title{{Key: key, Type: core.TypeMovie, Title: "Pine", Released: time.Unix(1_000_000_000, 0)}}, upsertOpts{detail: true, browsable: true}); err != nil {
			t.Fatal(err)
		}
		ranks = append(ranks, rootSearchRank{key: key})
	}
	if _, err := c.db.ExecContext(ctx, `UPDATE catalog_titles SET adult=1 WHERE key=?`, core.MovieKey(1)); err != nil {
		t.Fatal(err)
	}
	for name, asked := range map[string]context.Context{
		"all facts": ctx,
		"cards":     core.WithSearchCardFacts(ctx),
		"summary":   core.WithSearchSummaryFacts(ctx),
	} {
		page, err := c.hydrateSearchRanks(asked, "pine", core.CanonicalSearchPage{}, ranks)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != 1 || page.Items[0].Key != core.MovieKey(2) {
			t.Errorf("%s: shown are %+v", name, page.Items)
		}
	}
}

// A search that joins a reading which is just being given up reads itself.
func TestSearchThatJoinsAReadingGivenUpStillAnswers(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	if err := c.upsertMany(ctx, []core.Title{{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Pine", ContentRating: "PG", Released: time.Unix(1_000_000_000, 0)}},
		upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	if ready, err := c.StoredSearchReady(ctx); err != nil || !ready {
		t.Fatalf("the search is not ready: %v", err)
	}
	child := core.WithSearchLocalOnly(core.WithCatalogViewer(ctx, &core.User{ID: 7, MaxContentRating: "PG"}))
	filters := []core.Filter{{Type: core.TypeMovie, MaxContentRating: "PG"}}
	policy, args, err := c.searchRootAdmission(child, filtersOf(filters, rootKinds), "t.key")
	if err != nil {
		t.Fatal(err)
	}
	key, err := c.policyKey(child, rootKinds, policy, args)
	if err != nil {
		t.Fatal(err)
	}
	sets, givenUp := &c.viewerSets, &viewerReading{done: make(chan struct{})}
	sets.reading, sets.sets = map[string]*viewerReading{key: givenUp}, map[string]*viewerSet{}
	go func() {
		for givenUp.wait.Load() == 0 {
			time.Sleep(time.Millisecond)
		}
		sets.mu.Lock()
		delete(sets.reading, key)
		givenUp.err = context.Canceled
		sets.mu.Unlock()
		close(givenUp.done)
	}()
	c.searchJudge = searchJudgeLimits{oneByOne: -1, noExceptions: true}
	page, _, err := c.StoredRootSearchPage(child, "pine", []core.MediaType{core.TypeMovie}, filters, core.SearchPageOrder{TotalWait: time.Minute}, 0, 5, nil, nil, nil, nil)
	if err != nil || page.Total != 1 || len(page.Items) != 1 {
		t.Fatalf("%d of %d titles, %v", len(page.Items), page.Total, err)
	}
}

// Where a few of the first titles are not for the viewer, a page asks about some
// more to fill their places, not about four times as many again.
func TestPageAsksOnlyForTheMissingTitles(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	var titles []core.Title
	for i := range 400 {
		title := core.Title{Key: core.MovieKey(int64(i + 1)), Type: core.TypeMovie, Title: fmt.Sprintf("The Pine %d", i), Released: time.Unix(1_000_000_000, 0),
			Popularity: float64(900 - i), VoteCount: 1000, ContentRating: "PG"}
		if i%10 == 3 {
			title.Released = c.now().AddDate(1, 0, 0)
		}
		titles = append(titles, title)
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	child := core.WithSearchLocalOnly(core.WithCatalogViewer(ctx, &core.User{ID: 7, MaxContentRating: "PG"}))
	m, err := c.matchTitles(child, parseSearchQuery("the pine"), []core.MediaType{core.TypeMovie}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	viewer, err := c.admissionOf(child, m, []core.Filter{{Type: core.TypeMovie, MaxContentRating: "PG"}})
	if err != nil {
		t.Fatal(err)
	}
	hits, err := m.all(child)
	if err != nil {
		t.Fatal(err)
	}
	found, _, err := c.firstMatches(child, m, hits, nil, viewer, 55)
	if err != nil || len(found) != 55 {
		t.Fatalf("%d titles, %v", len(found), err)
	}
	if m.cost.asked > 75 {
		t.Errorf("it was asked about %d titles to show 55", m.cost.asked)
	}
}

// A title from outside the library that the library has under another number is
// shown once, as the library's, on whichever page: the pages together are the list.
func TestTitleFromOutsideIsLookedUpBeforeItIsPassed(t *testing.T) {
	s := startSearchServer(t, t.TempDir())
	defer s.stop()
	ctx := core.WithSearchLocalOnly(core.WithCatalogViewer(t.Context(), &core.User{ID: 7}))
	released := time.Unix(1_000_000_000, 0)
	var titles, outside []core.Title
	for i := range 9 {
		titles = append(titles, core.Title{Key: core.MovieKey(core.AllocatedTitleBase + int64(i) + 1), Type: core.TypeMovie, IDs: core.IDs{TMDB: int64(70 + i)}, Title: fmt.Sprintf("Quiet Harbour %d", i),
			Released: released, Popularity: float64(90 - i)})
		if i%3 == 0 {
			outside = append(outside, core.Title{Key: core.MovieKey(70 + int64(i)), Type: core.TypeMovie, IDs: core.IDs{TMDB: int64(70 + i)}, Title: fmt.Sprintf("Quiet Harbour %d", i),
				Released: released, SearchScore: 0.9 - float64(i)/100})
		}
	}
	if err := s.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	s.follow()
	read := func(offset, limit int) (keys []core.RatingKey) {
		m, err := s.matchTitles(ctx, parseSearchQuery("quiet"), []core.MediaType{core.TypeMovie}, false, false)
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.WithValue(ctx, titleMatchesKey{}, m)
		if notStored := s.notStored(ctx, []core.RatingKey{titles[0].Key, outside[0].Key}); notStored(titles[0].Key) || !notStored(outside[0].Key) {
			t.Fatal("the memory does not say what is stored")
		}
		page, err := s.readSearchRootPage(ctx, "quiet", nil, outside, []core.Filter{{Type: core.TypeMovie}}, nil, core.SearchPageOrder{NoTotal: true}, offset, limit, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, title := range page.Items {
			keys = append(keys, title.Key)
		}
		return keys
	}
	whole := read(0, 20)
	if len(whole) != len(titles) {
		t.Fatalf("shown are %d titles, want %d", len(whole), len(titles))
	}
	var pages []core.RatingKey
	for offset := 0; offset < len(whole); offset += 2 {
		pages = append(pages, read(offset, 2)...)
	}
	if !slices.Equal(pages, whole) {
		t.Errorf("the pages\n%v are not the list\n%v", pages, whole)
	}
}

// What the library knows of a title counts, whatever a list from outside says of it:
// an adult title is not shown, one over the viewer's limit neither, also where that has
// been written a moment ago.
func TestTitleFromOutsideIsJudgedByWhatIsStored(t *testing.T) {
	s := startSearchServer(t, t.TempDir())
	defer s.stop()
	ctx := t.Context()
	released := time.Unix(1_000_000_000, 0)
	title := func(id int64, adult bool, rating string) core.Title {
		return core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, IDs: core.IDs{TMDB: id}, Title: "Quiet Harbour", Released: released, Adult: adult, ContentRating: rating}
	}
	write := func(titles ...core.Title) {
		t.Helper()
		if err := s.upsertMany(ctx, titles, upsertOpts{detail: true}); err != nil {
			t.Fatal(err)
		}
	}
	write(title(1, true, ""), title(2, false, "PG"), title(3, false, "R"))
	s.follow()
	write(title(4, true, ""), title(5, false, "R")) // the file has not heard of these
	adult := title(2, true, "PG")
	if _, err := s.db.ExecContext(ctx, `UPDATE catalog_titles SET adult=1 WHERE key=?`, adult.Key); err != nil {
		t.Fatal(err)
	}
	var outside []core.Title
	for id := range int64(6) {
		outside = append(outside, title(id+1, false, ""))
	}
	for name, viewer := range map[string]*core.User{"an open viewer": {ID: 7}, "a child": {ID: 8, MaxContentRating: "PG-13"}} {
		m, err := s.matchTitles(ctx, parseSearchQuery("quiet"), []core.MediaType{core.TypeMovie}, false, false)
		if err != nil {
			t.Fatal(err)
		}
		search := context.WithValue(core.WithSearchLocalOnly(core.WithCatalogViewer(ctx, viewer)), titleMatchesKey{}, m)
		notStored := s.notStored(search, titleKeys(outside))
		for _, row := range outside {
			if notStored(row.Key) != (row.Key == core.MovieKey(6)) {
				t.Errorf("%d is taken for not stored: %v", row.Key, notStored(row.Key))
			}
		}
		for _, row := range s.reloadSearchRows(search, outside) {
			want := map[core.RatingKey]core.Title{core.MovieKey(1): title(1, true, ""), core.MovieKey(2): adult, core.MovieKey(3): title(3, false, "R"),
				core.MovieKey(4): title(4, true, ""), core.MovieKey(5): title(5, false, "R"), core.MovieKey(6): title(6, false, "")}[row.Key]
			if row.Adult != want.Adult || row.ContentRating != want.ContentRating {
				t.Errorf("%s: %d is adult %v, %q", name, row.Key, row.Adult, row.ContentRating)
			}
		}
	}
	if s.notStored(ctx, []core.RatingKey{core.MovieKey(6)})(core.MovieKey(6)) {
		t.Error("outside a search nothing is certain")
	}
}

// Right after a start, and while popularities come in, the file is thousands of titles
// behind the database. That says nothing of a title from outside.
func TestTitleFromOutsideIsNotLookedUpWhileTheFileIsFarBehind(t *testing.T) {
	s := startSearchServer(t, t.TempDir())
	defer s.stop()
	s.add(movie(1), "Quiet Harbour")
	s.follow()
	s.exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<5000)
		INSERT INTO catalog_titles(key,type,title,popularity) SELECT 1000000000010000+i,'movie','Pine',3 FROM n`)
	m, err := s.matchTitles(t.Context(), parseSearchQuery("quiet"), []core.MediaType{core.TypeMovie}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	written, outside := core.MovieKey(10_007), core.MovieKey(77)
	notStored := s.notStored(context.WithValue(t.Context(), titleMatchesKey{}, m), []core.RatingKey{movie(1), written, outside})
	if notStored(movie(1)) || notStored(written) || !notStored(outside) {
		t.Errorf("not stored are taken to be: a stored title %v, one written now %v, one from outside %v", notStored(movie(1)), notStored(written), notStored(outside))
	}
}

// A film found by exactly a name that it has elsewhere counts as named so. The names
// come from the file, and from the database only those of a film that is new.
func TestPageKnowsTheOtherNamesOfItsTitles(t *testing.T) {
	s := startSearchServer(t, t.TempDir())
	defer s.stop()
	add := func(n int) {
		s.add(movie(n), fmt.Sprintf("Pine %d", n))
		s.exec(`INSERT INTO catalog_alt_titles(key,title) VALUES(?,?)`, movie(n), "Quiet Harbour")
	}
	add(1)
	s.follow()
	add(2) // the file has not heard of it
	for _, tc := range []struct {
		film int
		asks bool
	}{{1, false}, {2, true}} {
		ctx, stats := store.WithQueryStats(core.WithSearchLocalOnly(core.WithCatalogViewer(t.Context(), &core.User{ID: 7})))
		stats.TrackAllStatements()
		m, err := s.matchTitles(ctx, parseSearchQuery("quiet harbour"), []core.MediaType{core.TypeMovie}, false, false)
		if err != nil {
			t.Fatal(err)
		}
		page, err := s.hydrateSearchRanks(context.WithValue(ctx, titleMatchesKey{}, m), "quiet harbour", core.CanonicalSearchPage{}, []rootSearchRank{{key: movie(tc.film)}})
		if err != nil || len(page.Items) != 1 || page.Items[0].SearchExactName != "quiet harbour" {
			t.Fatalf("%d: %+v, %v", tc.film, page.Items, err)
		}
		asked := slices.ContainsFunc(stats.Statements(), func(q store.StatementStat) bool {
			return strings.Contains(q.SQL, "SELECT key,title FROM catalog_alt_titles")
		})
		if asked != tc.asks {
			t.Errorf("%d: the names were read from the database: %v", tc.film, asked)
		}
	}
}

// The file has the other names of a title as folded words. A name of each kind answers
// a query exactly as it does written as it is.
func TestFoldedNamesAnswerAsTheyAreWritten(t *testing.T) {
	names := []string{"Fast & Furious", "Fast and Furious", "Rocky II", "Rocky 2", "Rocky Two", "Se7en", "M*A*S*H", "Spider-Man: No Way Home", "Amélie", "L'Été", "WALL·E", "Ærøskøbing Straße",
		"Москва слезам не верит", "千と千尋の神隠し", "기생충", "สวัสดี โลก", "The Godfather Part II", "Alien³", "½ Mensch", "(500) Days of Summer", "Ocean's Eleven", "Ocean's 11", "X-Men", "AT&T", "Nº 5", "I, Robot", "1", "$9.99", "Ringu", "The", "A", "9½ Weeks"}
	queries := append(slices.Clone(names), "rocky", "seven", "spiderman no way home", "spider man", "amelie", "lete", "mash", "wall e", "strasse", "godfather 2", "alien 3", "oceans eleven", "oceans 11", "xmen", "x men", "at t", "fast furious", "500 days of summer", "神隠し")
	exact, compared := 0, 0
	for _, query := range queries {
		match := TitleNameMatcher(query)
		q := parseSearchQuery(query)
		q.literalSequels = true
		for _, name := range names {
			written := core.Title{Type: core.TypeMovie, Title: "Quiet Harbour", AlternativeTitles: []string{name}}
			folded := written
			folded.AlternativeTitles = []string{foldedSearchName(name)}
			if a, b := match(written), match(folded); a != b {
				t.Errorf("%q answers %q with %v, folded with %v", name, query, a, b)
			}
			var scratch []int
			a, b := scoreName(q, searchWords(name), &scratch), scoreName(q, searchWords(foldedSearchName(name)), &scratch)
			if a != b {
				t.Errorf("%q answers %q with %v, folded with %v", name, query, a, b)
			}
			if compared++; a == 1 {
				exact++
			}
		}
	}
	if exact < len(names) {
		t.Errorf("of %d comparisons only %d are exact", compared, exact)
	}
}
