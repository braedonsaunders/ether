package collections

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func newSieveService(t *testing.T, titles int) (*Service, *snapshot, time.Time) {
	t.Helper()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	db := store.OpenTest(t)
	clock := now
	cat, err := catalog.New(db, nil, config.Catalog{}, slog.Default(), catalog.WithNow(func() time.Time { return clock }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)
	seedParityCatalogue(t, t.Context(), cat, &clock, now, titles)
	// Shows with an episode of their own date.
	for i := 0; i < 60; i += 5 {
		show := core.ShowKey(int64(i + 1))
		for n, at := range []time.Time{now.AddDate(0, 0, -i-1), now.AddDate(0, 0, 9)} {
			if _, err := db.Exec(`INSERT INTO catalog_titles(key,type,title,show_key,season,episode,released_ts,browsable,fetched_at) VALUES(?,'episode','E',?,1,?,?,1,1)`,
				int64(core.EpisodeKey(int64(i+1), 1, n+1)), int64(show), n+1, at.Unix()); err != nil {
				t.Fatal(err)
			}
		}
	}
	s, err := New(db, cat, slog.Default(), WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	snap, err := wholeCatalogue(t.Context(), s.mirror, now)
	if err != nil {
		t.Fatal(err)
	}
	return s, snap, now
}

func smallEvaluations(t *testing.T, keep, piece int) {
	wasKeep, wasPiece := keepMost, pieceTitles
	keepMost, pieceTitles = keep, piece
	t.Cleanup(func() { keepMost, pieceTitles = wasKeep, wasPiece })
}

// byHand evaluates a spec over the whole catalogue in memory: its members, how many
// match, and those that meet no shared rule.
func byHand(t *testing.T, s *Service, whole *snapshot, sp core.CollectionSpec, now time.Time) (keys []core.RatingKey, total int, unshared map[core.RatingKey]bool) {
	t.Helper()
	rules, err := compileRules(sp.Rules)
	if err != nil {
		t.Fatal(err)
	}
	excludes, err := compileRules(sp.Exclude)
	if err != nil {
		t.Fatal(err)
	}
	var personal []*rule
	rules = splitPersonal(rules, &personal)
	any := sp.Match == MatchAny && len(personal) > 0
	ec := &evalCtx{now: now, airMatches: map[*rule]map[core.RatingKey]bool{}}
	for _, r := range append(slices.Clone(rules), excludes...) {
		if err := s.loadTitleRule(t.Context(), ec, r); err != nil {
			t.Fatal(err)
		}
		if r.airDateRule() {
			if ec.airMatches[r], err = s.mirror.MatchingAirDateShows(t.Context(), r.airDateQuery(now)); err != nil {
				t.Fatal(err)
			}
		}
	}
	unshared = map[core.RatingKey]bool{}
	var kept []*cand
	for i, e := range whole.order {
		if sp.MediaType != MediaMixed && string(e.typ) != sp.MediaType || e.released == 0 || e.released > now.Unix() || slices.Contains(sp.ExcludeKeys, e.key.String()) {
			continue
		}
		c := &cand{e: e, order: i}
		shared := (!any || len(rules) > 0) && matchesRules(c, rules, sp.Match, ec)
		if !shared && !any || slices.ContainsFunc(excludes, func(x *rule) bool { return x.match(e, ec) }) {
			continue
		}
		if shared {
			total++
		} else {
			unshared[e.key] = true
		}
		kept = append(kept, c)
	}
	if sp.Sort == "latestEpisode" || sp.Sort == "latestSeasonPremiere" {
		if err := s.loadAirDates(t.Context(), airShows(kept), sp.Sort, now); err != nil {
			t.Fatal(err)
		}
	}
	sortCands(kept, sp.Sort, sp.SortDesc, randomSeed("seed", sp, now))
	kept = sharedFirst(kept, unshared, keepMost)
	for _, c := range kept[:min(len(kept), keepMost)] {
		keys = append(keys, c.e.key)
	}
	return keys, total, unshared
}

// An evaluation that lets most of the catalogue go gives the same list, in the same order,
// with the same number of matches as one that holds all of it.
func TestAnEvaluationInPiecesGivesTheSameList(t *testing.T) {
	smallEvaluations(t, 25, 110)
	s, whole, now := newSieveService(t, 1200)
	sorts := []string{"popularity", "rating", "released", "title", "added", "source", "random", "personal", "latestEpisode"}
	media := []string{MediaMixed, MediaMovie, MediaMixed, MediaShow}
	templates := append(parityTemplates(),
		parityTemplate{name: "no rule", match: MatchAll},
		parityTemplate{name: "any: a viewer's rule | western", match: MatchAny, rules: []core.CollectionRule{pr("watched", "is", true), pr("genre", "is", []string{"Western"})}},
		parityTemplate{name: "any: a viewer's rule | drama", match: MatchAny, rules: []core.CollectionRule{pr("watched", "is", true), pr("genre", "is", []string{"Drama"})}},
		parityTemplate{name: "any: a viewer's rule alone", match: MatchAny, rules: []core.CollectionRule{pr("watched", "is", true)}},
		parityTemplate{name: "all: aired lately + drama", match: MatchAll, rules: []core.CollectionRule{pr("latestEpisode", "within", "30d"), pr("genre", "isNot", []string{"Western"})}},
		parityTemplate{name: "any: aired lately | drama", match: MatchAny, rules: []core.CollectionRule{pr("latestEpisode", "within", "30d"), pr("genre", "is", []string{"Drama"})}},
		parityTemplate{name: "exclude: aired lately", match: MatchAll, exclude: []core.CollectionRule{pr("latestEpisode", "within", "30d")}},
		parityTemplate{name: "exclude: person", match: MatchAll, rules: []core.CollectionRule{pr("year", "gte", 1990)}, exclude: []core.CollectionRule{pr("person", "in", []any{map[string]any{"id": 5}})}},
	)
	checked, trimmed := 0, 0
	for i, tpl := range templates {
		every := i >= len(parityTemplates())
		for j, order := range sorts {
			if !every && j != i%len(sorts) && j != (i+4)%len(sorts) {
				continue
			}
			sp := core.CollectionSpec{Name: "Parity", MediaType: media[(i+j)%len(media)], Match: tpl.match, Refresh: RefreshDaily, LocalOnly: true,
				Sources: []core.CollectionSource{{Kind: "catalog"}}, Rules: tpl.rules, Exclude: tpl.exclude,
				Sort: order, SortDesc: (i+j)%2 == 0, ExcludeKeys: []string{core.MovieKey(2).String()}}
			name := fmt.Sprintf("%s, %s by %s", tpl.name, sp.MediaType, order)
			if slices.ContainsFunc(append(slices.Clone(sp.Rules), sp.Exclude...), func(r core.CollectionRule) bool { return r.Field == "watchProvider" }) {
				continue // needs its provider's titles
			}
			got, err := s.evaluate(t.Context(), sp, evalOptions{seed: "seed", persist: true, now: now})
			if err != nil {
				if strings.Contains(tpl.name, "unknown label") {
					continue
				}
				t.Errorf("%s: %v", name, err)
				continue
			}
			keys, total, unshared := byHand(t, s, whole, got.spec, now)
			checked++
			if total > keepMost {
				trimmed++
			}
			if !slices.Equal(got.keys, keys) || got.total != total {
				t.Errorf("%s: %d titles of %d, by hand %d of %d\n%v\n%v", name, len(got.keys), got.total, len(keys), total, got.keys, keys)
				continue
			}
			for _, k := range keys {
				if got.unshared[k] != unshared[k] {
					t.Errorf("%s: %s meets a shared rule: %v, by hand %v", name, k, !got.unshared[k], !unshared[k])
					break
				}
			}
			if said := slices.ContainsFunc(got.warnings, func(w string) bool { return strings.Contains(w, "only the first") }); said != (total > keepMost) {
				t.Errorf("%s: says that titles are left out: %v, %d of %d", name, said, len(keys), total)
			}
		}
	}
	if checked < 150 || trimmed < 50 {
		t.Errorf("%d lists compared, %d longer than is kept", checked, trimmed)
	}
}

// What an evaluation reads and holds: credits, keywords and genres only where a rule that
// the statement can't apply asks for them, and of the matches no more than it keeps.
func TestAnEvaluationReadsAndHoldsLittle(t *testing.T) {
	smallEvaluations(t, 25, 110)
	s, _, now := newSieveService(t, 1200)
	for _, tc := range []struct {
		name  string
		rules []core.CollectionRule
		facts int64
	}{
		{"no rule", nil, 0},
		{"by latest episode", nil, 0},
		{"aired since 2020", []core.CollectionRule{pr("latestEpisode", "gte", "2020-01-01")}, 0},
		{"since 1990", []core.CollectionRule{pr("year", "gte", 1990)}, 0},
		{"a genre", []core.CollectionRule{pr("genre", "is", []string{"Drama"})}, 0},
		{"a person", []core.CollectionRule{pr("person", "in", []any{map[string]any{"id": 5}})}, 0},
	} {
		ctx, stats := store.WithQueryStats(t.Context())
		stats.TrackAllStatements()
		sp := core.CollectionSpec{Name: "Reads", MediaType: MediaMixed, Match: MatchAll, Refresh: RefreshDaily, LocalOnly: true, Sort: "popularity", SortDesc: true,
			Sources: []core.CollectionSource{{Kind: "catalog"}}, Rules: tc.rules}
		if tc.name == "by latest episode" {
			sp.Sort = "latestEpisode"
		}
		res, err := s.evaluate(ctx, sp, evalOptions{seed: "seed", persist: true, now: now})
		if err != nil {
			t.Fatal(err)
		}
		var facts int64
		for _, st := range stats.Statements() {
			for _, table := range []string{"catalog_credits", "catalog_keywords", "catalog_genres", "catalog_studios", "catalog_countries"} {
				if strings.Contains(st.SQL, table) && !strings.HasPrefix(st.SQL, "SELECT t.key FROM catalog_titles t") {
					facts += st.Rows
				}
			}
		}
		if facts != tc.facts {
			t.Errorf("%s: read %d credits, keywords and the like, want %d", tc.name, facts, tc.facts)
		}
		if held := len(res.snap.entries); held > keepMost || res.total <= 0 {
			t.Errorf("%s: holds %d titles of %d", tc.name, held, res.total)
		}
	}
}

type askedTMDB struct {
	sync.Mutex
	shows map[core.RatingKey]bool
}

func (a *askedTMDB) GetJSON(_ context.Context, path string, _ url.Values, _ any) error {
	var id int64
	if n, _ := fmt.Sscanf(path, "/tv/%d", &id); n == 1 {
		a.Lock()
		a.shows[core.ShowKey(id)] = true
		a.Unlock()
	}
	return errors.New("no answer")
}

// Of the series without a date the most popular are asked for first.
func TestTheMostPopularSeriesAreAskedForFirst(t *testing.T) {
	smallEvaluations(t, 25, 110)
	s, whole, now := newSieveService(t, 1200)
	asked := &askedTMDB{shows: map[core.RatingKey]bool{}}
	s.api = newTMDBAPI(asked, func() time.Time { return now })
	dated, err := s.mirror.AirDates(t.Context(), now, false)
	if err != nil {
		t.Fatal(err)
	}
	var want []core.RatingKey
	for _, e := range whole.order {
		if e.typ == core.TypeShow && e.released != 0 && e.released <= now.Unix() && dated[e.key] == 0 {
			want = append(want, e.key)
		}
	}
	if len(want) <= airFetchBudget {
		t.Fatalf("only %d series without a date", len(want))
	}
	if _, err := s.evaluate(t.Context(), core.CollectionSpec{Name: "Aired", MediaType: MediaShow, Match: MatchAll, Refresh: RefreshDaily, Sort: "latestEpisode", SortDesc: true,
		Sources: []core.CollectionSource{{Kind: "catalog"}}}, evalOptions{seed: "seed", persist: true, now: now}); err != nil {
		t.Fatal(err)
	}
	for i, k := range want {
		if asked.shows[k] != (i < airFetchBudget) {
			t.Fatalf("number %d by popularity was asked for: %t, %d in all", i+1, asked.shows[k], len(asked.shows))
		}
	}
}

// The test view's cards have what they had: genres, and the rating a title's keywords give.
func TestATestViewShowsWholeCards(t *testing.T) {
	smallEvaluations(t, 25, 110)
	s, whole, _ := newSieveService(t, 600)
	sp := core.CollectionSpec{Name: "Cards", MediaType: MediaMixed, Match: MatchAll, Refresh: RefreshDaily, LocalOnly: true, Sort: "title",
		Sources: []core.CollectionSource{{Kind: "catalog"}}}
	p, err := s.PreviewBuild(t.Context(), sp, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Items) != 10 || len(p.BuildItems) != 25 || p.Total <= 25 {
		t.Fatalf("%d cards, %d of the build, %d in all", len(p.Items), len(p.BuildItems), p.Total)
	}
	for _, card := range append(p.Items, p.BuildItems...) {
		want := whole.entries[card.Key].card()
		if !slices.Equal(card.Genres, want.Genres) || !slices.Equal(card.Keywords, want.Keywords) || card.EnforcementRating != want.EnforcementRating || !slices.Equal(card.Studios, want.Studios) {
			t.Errorf("card %+v, want %+v", card, want)
		}
	}
}

// Two large evaluations that somebody waits for run at once. The others wait, and one
// that is ended meanwhile leaves nothing behind. A build that has the turn of the builds
// takes no place.
func TestLargeEvaluationsTakeTurns(t *testing.T) {
	s, _, _ := newSieveService(t, 60)
	var places []func()
	for range 2 {
		done, err := s.largeTurn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		places = append(places, done)
	}
	ctx, end := context.WithCancelCause(t.Context())
	waiting := make(chan error)
	go func() { _, err := s.largeTurn(ctx); waiting <- err }()
	end(errBuildSuperseded)
	if err := <-waiting; err != errBuildSuperseded {
		t.Errorf("ended with %v", err)
	}
	build, err := s.largeTurn(context.WithValue(t.Context(), hasTurnKey{}, true))
	if err != nil {
		t.Fatal(err)
	}
	build()
	places[0]()
	again, err := s.largeTurn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	again()
	places[1]()
	if len(s.largeWaited) != 0 {
		t.Errorf("%d places taken", len(s.largeWaited))
	}
}
