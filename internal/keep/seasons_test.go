package keep

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const pinsTable = `CREATE TABLE IF NOT EXISTS resolver_pins(rating_key BIGINT PRIMARY KEY, release_id TEXT NOT NULL, release_json TEXT NOT NULL,
 pinned_at BIGINT NOT NULL, last_status TEXT NOT NULL DEFAULT '', fallback INTEGER NOT NULL DEFAULT 0)`

// seasonFixture is the show 5 with episodes 1 to 4 of season 1 and episode 1 of
// season 2, of which episodes 1 to 3 of season 1 are kept, and a scripted
// search.
type seasonFixture struct {
	*testing.T
	s        *Store
	db       *sql.DB
	clock    *testClock
	svc      Service
	manager  Principal
	kept     map[int]Keep
	titles   map[core.RatingKey]*core.Title
	searched atomic.Int32
	asked    [][]int // the episodes each search was ranked for
	// review answers a search; before runs inside it, ahead of the answer.
	review func([]core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error)
	before func()
	held   map[string][]Place
}

func ep(n int) core.RatingKey { return core.EpisodeKey(5, 1, n) }

func newSeasonFixture(t *testing.T) *seasonFixture {
	t.Helper()
	s, db, clock := newTestStore(t)
	must(db.ExecContext(t.Context(), pinsTable))
	f := &seasonFixture{T: t, s: s, db: db, clock: clock, manager: actor(2, "sources.manage"), kept: map[int]Keep{}, titles: map[core.RatingKey]*core.Title{}}
	f.service(s)
	for n := 1; n <= 4; n++ {
		f.titles[ep(n)] = &core.Title{Key: ep(n), Type: core.TypeEpisode, ShowTitle: "Harbour", Season: 1, Episode: n, Released: testEpoch.AddDate(-1, 0, 0)}
	}
	next := core.EpisodeKey(5, 2, 1)
	f.titles[next] = &core.Title{Key: next, Type: core.TypeEpisode, ShowTitle: "Harbour", Season: 2, Episode: 1, Released: testEpoch.AddDate(-1, 0, 0)}
	for n := 1; n <= 3; n++ {
		f.keep(n)
	}
	f.review = f.packAndSingles
	return f
}

func (f *seasonFixture) service(s *Store) {
	f.svc = wishes(s)
	f.svc.CatalogTitle = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
		if t := f.titles[key]; t != nil {
			return t, nil
		}
		return nil, core.ErrNotFound
	}
	f.svc.Season = func(t *core.Title) (int, bool) { return t.Season, t.Type == core.TypeEpisode && t.Season > 0 }
	f.svc.Episodes = func(context.Context, core.RatingKey) (keys []core.RatingKey, err error) {
		for k := range f.titles {
			keys = append(keys, k)
		}
		return keys, nil
	}
	f.svc.HeldOn = func(context.Context) (map[string][]Place, bool) { return f.held, true }
	f.svc.ReviewSeason = func(_ context.Context, episodes []core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) {
		f.searched.Add(1)
		var numbers []int
		for _, e := range episodes {
			numbers = append(numbers, e.Title.Episode)
		}
		f.asked = append(f.asked, numbers)
		if f.before != nil {
			f.before()
		}
		return f.review(episodes)
	}
}

// node is another server on the same database, with its own count of searches.
func (f *seasonFixture) node() *seasonFixture {
	n := &seasonFixture{T: f.T, s: f.clock.store(f.db), db: f.db, clock: f.clock, manager: f.manager, kept: f.kept, titles: f.titles}
	n.service(n.s)
	n.review = n.packAndSingles
	return n
}

func (f *seasonFixture) keep(n int) {
	f.Helper()
	f.kept[n] = must(f.svc.Keep(f.Context(), Principal{Owner: true, ID: 1}, ep(n)))
}

// waits leaves episode n's job waiting for a release, as a pick finds it.
func (f *seasonFixture) waits(n int) {
	f.Helper()
	jobs := must(f.s.Jobs(f.Context(), f.kept[n].ID))
	j := jobs[len(jobs)-1]
	j.Status, j.Outcome = JobParked, JobWaiting
	must(f.s.UpdateJob(f.Context(), j))
}

// packRow is a pack of season 1 as the ranking for episode n gives it.
func packRow(i, n int, name string, episodes ...int) core.Release {
	r := torrentRow(i, name)
	r.Info.Seasons, r.Info.Episodes, r.Info.FullSeason = []int{1}, episodes, len(episodes) == 0
	parent := r.ID
	r.Target = &core.ReleaseTarget{Season: 1, Episode: n, PackID: parent}
	r.ID = core.TargetReleaseID(parent, *r.Target)
	return r
}

func singleRow(i, n int) core.Release {
	r := torrentRow(i, fmt.Sprintf("Harbour.S01E%02d.1080p.WEB.H264-GRP", n))
	r.Info.Seasons, r.Info.Episodes = []int{1}, []int{n}
	return r
}

// packAndSingles answers with a season pack, a pack of episodes 2 and 3 and a
// single of each episode.
func (f *seasonFixture) packAndSingles(episodes []core.KeepSeasonEpisode) (out []core.KeepSeasonReview, err error) {
	for _, e := range episodes {
		n := e.Title.Episode
		var r core.KeepSeasonReview
		r.Eligible = []core.Release{packRow(1, n, "Harbour.S01.1080p.WEB.H264-GRP")}
		if n == 2 || n == 3 {
			r.Eligible = append(r.Eligible, packRow(2, n, "Harbour.S01E02E03.1080p.WEB.H264-GRP", 2, 3))
		}
		for m := 1; m <= 4; m++ {
			if m == n {
				r.Eligible = append(r.Eligible, singleRow(10+m, m))
			} else {
				r.RuledOut = append(r.RuledOut, core.KeepRuledOut{Release: singleRow(10+m, m), Reason: core.KeepEpisodeMismatch})
			}
		}
		out = append(out, r)
	}
	return out, nil
}

func (f *seasonFixture) press(n int) SeasonCandidates {
	f.Helper()
	return must(f.svc.SearchSeason(f.Context(), f.manager, ep(n)))
}

func (f *seasonFixture) read(n int) SeasonCandidates {
	f.Helper()
	return must(f.svc.SeasonCandidates(f.Context(), f.manager, ep(n)))
}

func names(rows []Candidate) (out []string) {
	for _, r := range rows {
		out = append(out, r.Name)
	}
	return out
}

// One search lists the packs and the singles for every kept episode of the
// season, each release stored once, and says of a pack what is known of it.
func TestSeasonSearch(t *testing.T) {
	f := newSeasonFixture(t)
	f.held = map[string][]Place{hash(1): {{Account: "one", Finished: true}, {Account: "two"}}}
	if got := f.read(1); got.State != CandidatesNone || got.Search != "" || f.searched.Load() != 0 {
		t.Fatalf("before a search %+v", got)
	}
	got := f.press(1)
	if f.searched.Load() != 1 || !slices.Equal(f.asked[0], []int{1, 2, 3}) {
		t.Fatalf("%d searches for %v", f.searched.Load(), f.asked)
	}
	if got.State != CandidatesReady || got.Search != SeasonDone || got.Season != 1 || !got.NextSearchAt.Equal(testEpoch.Add(seasonRest)) || len(got.RuledOut) != 0 {
		t.Fatalf("pressed %+v", got)
	}
	pack, both, single := "Harbour.S01.1080p.WEB.H264-GRP", "Harbour.S01E02E03.1080p.WEB.H264-GRP", "Harbour.S01E%02d.1080p.WEB.H264-GRP"
	for n, want := range map[int][]string{1: {pack, fmt.Sprintf(single, 1)}, 2: {pack, both, fmt.Sprintf(single, 2)}, 3: {pack, both, fmt.Sprintf(single, 3)}} {
		got := f.read(n)
		if !slices.Equal(names(got.Eligible), want) {
			t.Errorf("episode %d: %v", n, names(got.Eligible))
		}
		for i, c := range got.Eligible {
			if c.Rank != i+1 || c.Token == "" {
				t.Errorf("episode %d row %+v", n, c)
			}
		}
	}
	rows := f.read(2).Eligible
	if want := (&Pack{Seasons: []int{1}, Contents: PackUnknown, KeptEpisodes: []int{}, Accounts: f.held[hash(1)]}); !reflect.DeepEqual(rows[0].Pack, want) || rows[0].Held != HeldYes {
		t.Errorf("season pack %+v held %s", rows[0].Pack, rows[0].Held)
	}
	if want := (&Pack{Seasons: []int{1}, Contents: PackNamed, KeptEpisodes: []int{2, 3}, Accounts: []Place{}}); !reflect.DeepEqual(rows[1].Pack, want) {
		t.Errorf("part pack %+v", rows[1].Pack)
	}
	if rows[2].Pack != nil {
		t.Errorf("a single has a pack %+v", rows[2].Pack)
	}
	var stored string
	var byPerson bool
	check(t, f.db.QueryRowContext(t.Context(), `SELECT releases,listed_at>0 AND person_listed_at=listed_at FROM keep_season_searches`).Scan(&stored, &byPerson))
	if n := strings.Count(stored, `"`+pack+`"`); n != 1 || !byPerson {
		t.Errorf("the pack is stored %d times, by a person's search %t", n, byPerson)
	}
	// The title's own list is another one.
	if got := must(f.svc.Candidates(t.Context(), f.manager, ep(1))); got.State != CandidatesNone {
		t.Errorf("own list %+v", got)
	}
}

// A stored file list says which kept episodes a pack has, and nothing is said
// without one.
func TestSeasonPackContents(t *testing.T) {
	for _, tc := range []struct {
		name  string
		has   []bool
		known bool
		err   error
		want  Pack
	}{
		{"known", []bool{true, false, true}, true, nil, Pack{Contents: PackKnown, KeptEpisodes: []int{1, 3}}},
		{"none of them", []bool{false, false, false}, true, nil, Pack{Contents: PackKnown, KeptEpisodes: []int{}}},
		{"no list", nil, false, nil, Pack{Contents: PackUnknown, KeptEpisodes: []int{}}},
		{"unreadable", nil, false, errors.New("read"), Pack{Contents: PackUnknown, KeptEpisodes: []int{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSeasonFixture(t)
			f.svc.PackEpisodes = func(_ context.Context, r core.Release, titles []*core.Title) ([]bool, bool, error) {
				if r.InfoHash != hash(1) || len(titles) != 3 {
					t.Errorf("read %+v for %d", r, len(titles))
				}
				return tc.has, tc.known, tc.err
			}
			if p := f.press(1).Eligible[0].Pack; p.Contents != tc.want.Contents || !slices.Equal(p.KeptEpisodes, tc.want.KeptEpisodes) {
				t.Errorf("%+v", p)
			}
		})
	}
}

// Within seasonRest of a start nobody searches the season again: from any of
// its episodes, on another node, and after a search that failed, or whose node
// stopped in the middle. An episode that was not part of it may.
func TestSeasonSecondPress(t *testing.T) {
	failed := func([]core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) {
		return nil, errors.New("indexers down")
	}
	for _, tc := range []struct {
		name   string
		first  func(*seasonFixture)
		then   func(*seasonFixture)
		press  int
		after  time.Duration
		search int32 // the second press's
		state  string
	}{
		{name: "same episode", press: 1, state: SeasonDone},
		{name: "another episode", press: 2, state: SeasonDone},
		{name: "at the end", press: 1, after: seasonRest - time.Millisecond, state: SeasonDone},
		{name: "after it", press: 1, after: seasonRest, search: 1, state: SeasonDone},
		{name: "after a failure", first: func(f *seasonFixture) { f.review = failed }, press: 1, state: SeasonFailed},
		{name: "after nothing found", first: func(f *seasonFixture) {
			f.review = func(e []core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) {
				return make([]core.KeepSeasonReview, len(e)), nil
			}
		}, press: 1, state: SeasonDone},
		{name: "another node", then: func(f *seasonFixture) { f.service(f.clock.store(f.db)) }, press: 1, state: SeasonDone},
		{name: "kept since", then: func(f *seasonFixture) { f.keep(4) }, press: 4, search: 1, state: SeasonDone},
		{name: "another kept since", then: func(f *seasonFixture) { f.keep(4) }, press: 1, state: SeasonDone},
		{name: "bound since", then: func(f *seasonFixture) {
			must(f.db.ExecContext(f.Context(), `UPDATE keep_bindings SET revision=revision+1 WHERE title_key=?`, ep(1)))
		}, press: 1, search: 1, state: SeasonDone},
		{name: "a stopped node", first: func(f *seasonFixture) { f.crash() }, press: 1, state: SeasonSearching},
		{name: "a stopped node, later", first: func(f *seasonFixture) { f.crash() }, press: 1, after: seasonDeadline, state: SeasonFailed},
		{name: "a stopped node, after the rest", first: func(f *seasonFixture) { f.crash() }, press: 1, after: seasonRest, search: 1, state: SeasonDone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSeasonFixture(t)
			if tc.first != nil {
				tc.first(f)
			}
			if f.searched.Load() == 0 {
				_, _ = f.svc.SearchSeason(t.Context(), f.manager, ep(1))
			}
			if tc.then != nil {
				tc.then(f)
			}
			f.clock.db = f.clock.db.Add(tc.after)
			f.review = f.packAndSingles
			before := f.searched.Load()
			got := f.press(tc.press)
			if n := f.searched.Load() - before; n != tc.search || got.Search != tc.state {
				t.Errorf("%d searches, state %s; want %d, %s", n, got.Search, tc.search, tc.state)
			}
		})
	}
}

// crash leaves the season as a node does that stops in its search.
func (f *seasonFixture) crash() {
	f.Helper()
	f.searched.Add(1)
	pressed := seasonEpisode{keep: f.kept[1], title: f.titles[ep(1)]}
	if _, reserved, err := f.s.reserveSeason(f.Context(), seasonKey{core.ShowKey(5), 1}, "gone", ep(1), []seasonEpisode{pressed}); err != nil || !reserved {
		f.Fatal(reserved, err)
	}
}

// The start is on record, for every node to read, before the search goes out.
func TestSeasonStampedFirst(t *testing.T) {
	f := newSeasonFixture(t)
	other := f.node()
	ran := false
	f.before = func() {
		ran = true
		got := must(other.svc.SearchSeason(t.Context(), f.manager, ep(2)))
		if got.Search != SeasonSearching || got.State != CandidatesNone {
			t.Errorf("read during the search %+v", got)
		}
	}
	f.press(1)
	if !ran || other.searched.Load() != 0 || f.searched.Load() != 1 {
		t.Errorf("ran %v, %d and %d searches", ran, f.searched.Load(), other.searched.Load())
	}
}

// A search that brings nothing new leaves the list and its tokens of the one
// before, and an answer that comes after another search began is not stored.
func TestSeasonKeepsLastList(t *testing.T) {
	f := newSeasonFixture(t)
	first := f.press(2)
	f.clock.db = f.clock.db.Add(seasonRest)
	silent := core.KeepSeasonReview{Err: core.ErrSourceUnavailable}
	for name, review := range map[string]func([]core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error){
		"failed": func([]core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) { return nil, errors.New("down") },
		"panic":  func([]core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) { panic("search") },
		"no answer": func(e []core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) {
			return slices.Repeat([]core.KeepSeasonReview{silent}, len(e)), nil
		},
	} {
		f.review = review
		if _, err := f.svc.SearchSeason(t.Context(), f.manager, ep(2)); !errors.Is(err, ErrSearchFailed) {
			t.Errorf("%s: %v", name, err)
		}
		got := f.read(2)
		if got.Search != SeasonFailed || got.State != CandidatesReady || !reflect.DeepEqual(got.Eligible, first.Eligible) {
			t.Errorf("%s: %+v", name, got)
		}
		f.clock.db = f.clock.db.Add(seasonRest)
	}
	f.review = f.packAndSingles
	f.before = func() {
		must(f.db.ExecContext(t.Context(), `UPDATE keep_season_searches SET search_id='another'`))
	}
	f.press(2)
	if got := f.read(2); !reflect.DeepEqual(got.Eligible, first.Eligible) {
		t.Errorf("a replaced search stored %+v", got)
	}
}

// An episode kept, bound or pinned otherwise while the search ran has no list
// from it; the others have theirs.
func TestSeasonChangedMeanwhile(t *testing.T) {
	for name, change := range map[string]func(f *seasonFixture){
		"bound": func(f *seasonFixture) {
			must(f.db.ExecContext(f.Context(), `UPDATE keep_bindings SET revision=revision+1 WHERE title_key=?`, ep(2)))
		},
		"profile": func(f *seasonFixture) {
			must(f.db.ExecContext(f.Context(), `UPDATE keep_titles SET profile='other',revision=revision+1 WHERE title_key=?`, ep(2)))
		},
		"pinned": func(f *seasonFixture) {
			must(f.db.ExecContext(f.Context(), `INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,'p','{}',1)`, ep(2)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSeasonFixture(t)
			f.before = func() { change(f) }
			if got := f.press(1); got.State != CandidatesReady {
				t.Errorf("episode 1 %+v", got)
			}
			if got := f.read(2); got.State != CandidatesNone || len(got.Eligible) != 0 {
				t.Errorf("episode 2 %+v", got)
			}
			if got := f.read(3); got.State != CandidatesReady {
				t.Errorf("episode 3 %+v", got)
			}
		})
	}
	t.Run("unkept", func(t *testing.T) {
		f := newSeasonFixture(t)
		f.before = func() { must(f.db.ExecContext(f.Context(), `DELETE FROM keep_titles WHERE id=?`, f.kept[2].ID)) }
		if got := f.press(1); got.State != CandidatesReady {
			t.Errorf("episode 1 %+v", got)
		}
		if _, err := f.svc.SeasonCandidates(t.Context(), f.manager, ep(2)); !errors.Is(err, ErrNotFound) {
			t.Error(err)
		}
	})
}

// What is refused costs no search and leaves no trace of one.
func TestSeasonRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *seasonFixture)
		who   Principal
		key   core.RatingKey
		want  error
	}{
		{"viewer", nil, actor(3, "sources.view"), ep(1), ErrForbidden},
		{"not kept", nil, actor(2, "sources.manage"), ep(4), ErrNotFound},
		{"no season", func(f *seasonFixture) { f.titles[ep(1)].Season = 0 }, actor(2, "sources.manage"), ep(1), ErrNoSeason},
		{"not catalogued", func(f *seasonFixture) { delete(f.titles, ep(1)) }, actor(2, "sources.manage"), ep(1), ErrSearchFailed},
		{"not out", func(f *seasonFixture) { f.titles[ep(1)].Released = testEpoch.AddDate(1, 0, 0) }, actor(2, "sources.manage"), ep(1), ErrNotReleased},
		{"pinned", func(f *seasonFixture) {
			must(f.db.ExecContext(f.Context(), `INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,'p','{}',1)`, ep(1)))
		}, actor(2, "sources.manage"), ep(1), ErrPinned},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSeasonFixture(t)
			if tc.setup != nil {
				tc.setup(f)
			}
			_, err := f.svc.SearchSeason(t.Context(), tc.who, tc.key)
			var rows int
			check(t, f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_season_searches`).Scan(&rows))
			if !errors.Is(err, tc.want) || f.searched.Load() != 0 || rows != 0 {
				t.Errorf("%v, %d searches, %d rows", err, f.searched.Load(), rows)
			}
		})
	}
	f := newSeasonFixture(t)
	if _, err := f.svc.SeasonCandidates(t.Context(), actor(3, "sources.view"), ep(1)); !errors.Is(err, ErrForbidden) {
		t.Error(err)
	}
}

// Which kept episodes a search is ranked for.
func TestSeasonEpisodes(t *testing.T) {
	f := newSeasonFixture(t)
	next := core.EpisodeKey(5, 2, 1)
	must(f.svc.Keep(t.Context(), Principal{Owner: true, ID: 1}, next))
	f.titles[ep(2)].Released = testEpoch.AddDate(0, 0, 1)
	delete(f.titles, ep(3))
	f.press(1)
	f.press2(next)
	if !reflect.DeepEqual(f.asked, [][]int{{1}, {1}}) {
		t.Errorf("ranked for %v", f.asked)
	}
	if a, b := f.read(1), must(f.svc.SeasonCandidates(t.Context(), f.manager, next)); a.Season != 1 || b.Season != 2 {
		t.Errorf("seasons %d and %d", a.Season, b.Season)
	}
}

func (f *seasonFixture) press2(key core.RatingKey) {
	f.Helper()
	must(f.svc.SearchSeason(f.Context(), f.manager, key))
}

// Every episode is ranked by its own keep's profile.
func TestSeasonProfiles(t *testing.T) {
	f := newSeasonFixture(t)
	must(f.db.ExecContext(t.Context(), `UPDATE keep_titles SET profile='small' WHERE title_key=?`, ep(2)))
	f.review = func(e []core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) {
		if e[0].Profile != "tv" || e[1].Profile != "small" || e[2].Profile != "tv" {
			t.Errorf("profiles %s, %s, %s", e[0].Profile, e[1].Profile, e[2].Profile)
		}
		return f.packAndSingles(e)
	}
	f.press(1)
	if a, b := f.read(1).Profile, f.read(2).Profile; a != "tv" || b != "small" {
		t.Errorf("stored %s, %s", a, b)
	}
}

// What the reviews say decides each episode's list, and one that lacks
// evidence takes nothing from the others.
func TestSeasonVerdicts(t *testing.T) {
	f := newSeasonFixture(t)
	f.review = func(e []core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) {
		out := must(f.packAndSingles(e))
		out[0].Err = errors.New("no title evidence")
		out[1].Err, out[1].IndexerRows = core.ErrSourceUnavailable, len(out[1].Eligible)
		return out, nil
	}
	if got := f.press(1); !got.Withheld || got.State != CandidatesNone || got.Search != SeasonDone || len(got.Eligible) != 0 {
		t.Errorf("withheld %+v", got)
	}
	if got := f.read(2); !got.Partial || got.State != CandidatesReady || len(got.Eligible) != 3 {
		t.Errorf("partial %+v", got)
	}
	if got := f.read(3); got.Partial || got.State != CandidatesReady {
		t.Errorf("complete %+v", got)
	}
}

// A row nobody could add has no token, and one Keep cannot take yet is
// stored and ranked like any other.
func TestSeasonTokens(t *testing.T) {
	f := newSeasonFixture(t)
	f.review = func(e []core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) {
		out := make([]core.KeepSeasonReview, len(e))
		nzb, noSource := singleRow(1, 1), singleRow(2, 1)
		nzb.Protocol, nzb.InfoHash = core.ProtocolUsenet, ""
		noSource.IndexerID = ""
		out[0].Eligible = []core.Release{nzb, noSource, singleRow(3, 1)}
		return out, nil
	}
	rows := f.press(1).Eligible
	if len(rows) != 3 || rows[0].Token != "" || rows[1].Token != "" || rows[2].Token == "" || rows[0].Rank != 1 || rows[2].Rank != 3 {
		t.Errorf("%+v", rows)
	}
}

// The lists stay within their bounds, take what does not fit from the end of
// every episode's list alike, and say how much that was.
func TestSeasonBounds(t *testing.T) {
	f := newSeasonFixture(t)
	const each = maxEligible + 30
	f.review = func(e []core.KeepSeasonEpisode) (out []core.KeepSeasonReview, _ error) {
		for _, x := range e {
			var r core.KeepSeasonReview
			for i := range each {
				r.Eligible = append(r.Eligible, singleRow(1000*x.Title.Episode+i, x.Title.Episode))
			}
			for i := range each {
				r.RuledOut = append(r.RuledOut, core.KeepRuledOut{Release: singleRow(10_000*x.Title.Episode+i, x.Title.Episode), Reason: core.KeepCamScreener})
			}
			out = append(out, r)
		}
		return out, nil
	}
	f.press(1)
	var stored string
	check(t, f.db.QueryRowContext(t.Context(), `SELECT releases FROM keep_season_searches`).Scan(&stored))
	if len(stored) > maxSeasonBytes+1024 {
		t.Errorf("stored %d bytes", len(stored))
	}
	total, least, most := 0, each, 0
	for n := 1; n <= 3; n++ {
		got := f.read(n)
		if len(got.Eligible) > maxEligible || len(got.RuledOut) > maxRuledOut || got.Omitted != 2*each-len(got.Eligible)-len(got.RuledOut) {
			t.Errorf("episode %d: %d eligible, %d ruled out, %d omitted", n, len(got.Eligible), len(got.RuledOut), got.Omitted)
		}
		if len(got.RuledOut) > 0 && got.RuledOut[0].Rank != each+1 {
			t.Errorf("episode %d: first ruled out has rank %d", n, got.RuledOut[0].Rank)
		}
		total += len(got.Eligible) + len(got.RuledOut)
		least, most = min(least, len(got.Eligible)), max(most, len(got.Eligible))
	}
	if total > maxSeasonReleases || total == 0 || most-least > 1 {
		t.Errorf("%d rows, eligible from %d to %d", total, least, most)
	}
}

// A pick from a season's list says so, ends the tokens of both lists of its
// title and of no other, and can be made again from neither.
func TestSeasonPick(t *testing.T) {
	f := newSeasonFixture(t)
	f.review = func(e []core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) {
		out := must(f.packAndSingles(e))
		for i := range out {
			out[i].Eligible[0].Private = true
		}
		return out, nil
	}
	f.svc.Review = func(context.Context, *core.Title, string) (core.KeepReview, error) {
		return core.KeepReview{Eligible: []core.Release{singleRow(12, 2)}}, nil
	}
	f.waits(2)
	f.waits(3)
	own := must(f.svc.SearchCandidates(t.Context(), f.manager, ep(2))).Eligible[0].Token
	list := f.press(2)
	want := packRow(1, 2, "Harbour.S01.1080p.WEB.H264-GRP")
	must(f.svc.Pick(t.Context(), f.manager, ep(2), list.Eligible[0].Token))
	jobs := must(f.s.Jobs(t.Context(), f.kept[2].ID))
	p, ok := ParsePick(jobs[len(jobs)-1].ResumeRelease)
	if !ok || !p.Season || !p.Private || p.Release != want.ID || p.Source != "idx" || p.Content != hash(1) || p.Name != want.Name {
		t.Fatalf("pick %+v", p)
	}
	if key, _ := TargetKey(p.Target); key != TargetKeyOf(want.Target) {
		t.Errorf("target %s", p.Target)
	}
	// Retry starts a new job for the same pick.
	f.waits(2)
	must(f.svc.Act(t.Context(), f.manager, ep(2), ActionRetry))
	after := must(f.s.Jobs(t.Context(), f.kept[2].ID))
	if q, _ := ParsePick(after[len(after)-1].ResumeRelease); len(after) != len(jobs)+1 || q != p {
		t.Fatalf("retried pick %+v, want %+v", q, p)
	}
	for _, token := range []string{own, list.Eligible[0].Token, list.Eligible[1].Token} {
		if _, err := f.svc.Pick(t.Context(), f.manager, ep(2), token); err == nil {
			t.Error("a revoked token picked")
		}
	}
	if got := f.read(2); len(got.Eligible) != 3 || got.Eligible[0].Token != "" {
		t.Errorf("revoked list %+v", got)
	}
	if _, err := f.svc.Pick(t.Context(), f.manager, ep(1), f.read(2).Eligible[0].Token); !errors.Is(err, ErrChoiceStale) {
		t.Error(err)
	}
	if got := f.read(3); got.Eligible[0].Token == "" {
		t.Error("another episode lost its tokens")
	}
	// From the title's own list the mark is not set.
	f.svc.Review = func(context.Context, *core.Title, string) (core.KeepReview, error) {
		return core.KeepReview{Eligible: []core.Release{singleRow(13, 3)}}, nil
	}
	must(f.svc.Pick(t.Context(), f.manager, ep(3), must(f.svc.SearchCandidates(t.Context(), f.manager, ep(3))).Eligible[0].Token))
	jobs = must(f.s.Jobs(t.Context(), f.kept[3].ID))
	if p, _ := ParsePick(jobs[len(jobs)-1].ResumeRelease); p.Season {
		t.Errorf("own pick %+v", p)
	}
}

// A waiting season pick keeps its mark when the content its title is bound to
// gets its final name, onto a new hold or a known one.
func TestSeasonPickRekey(t *testing.T) {
	for _, known := range []bool{false, true} {
		f := newSeasonFixture(t)
		ctx := t.Context()
		f.waits(1)
		b := must(f.s.Bindings(ctx, f.kept[1].ID))[0]
		if known {
			must(f.s.PutHold(ctx, Hold{Protocol: "usenet", ContentKey: "nzb:final"}))
		}
		b.HoldID, b.BoundBy = must(f.s.PutHold(ctx, Hold{Protocol: "usenet", ContentKey: "pre:first"})).ID, BoundByMatch
		check(t, f.s.Bind(ctx, b))
		must(f.svc.Pick(ctx, f.manager, ep(1), f.press(1).Eligible[0].Token))
		must(f.s.RekeyUsenet(ctx, b.HoldID, "nzb:final"))
		jobs := must(f.s.Jobs(ctx, f.kept[1].ID))
		if p, ok := ParsePick(jobs[len(jobs)-1].ResumeRelease); !ok || !p.Season || jobs[len(jobs)-1].Reason != ReasonPicked {
			t.Errorf("known %v: %+v", known, jobs[len(jobs)-1])
		}
	}
}

// Tokens end with the window, and with a change of the keep or the binding.
func TestSeasonExpiry(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*seasonFixture)
		want   string
	}{
		"within the window": {func(f *seasonFixture) { f.clock.db = f.clock.db.Add(candidateWindow - time.Millisecond) }, CandidatesReady},
		"after it":          {func(f *seasonFixture) { f.clock.db = f.clock.db.Add(candidateWindow) }, CandidatesExpired},
		"bound": {func(f *seasonFixture) {
			must(f.db.ExecContext(f.Context(), `UPDATE keep_bindings SET revision=revision+1 WHERE title_key=?`, ep(1)))
		}, CandidatesStale},
	} {
		f := newSeasonFixture(t)
		token := f.press(1).Eligible[0].Token
		f.waits(1)
		tc.change(f)
		got := f.read(1)
		if got.State != tc.want || (got.Eligible[0].Token != "") != (tc.want == CandidatesReady) {
			t.Errorf("%s: %+v", name, got)
		}
		if _, err := f.svc.Pick(t.Context(), f.manager, ep(1), token); (err == nil) != (tc.want == CandidatesReady) {
			t.Errorf("%s: pick %v", name, err)
		}
	}
}

// Two nodes that search at once send one search, and one that does not know
// the step sends none.
func TestSeasonConcurrentPresses(t *testing.T) {
	f := newSeasonFixture(t)
	other := f.node()
	done := make(chan error, 6)
	for i := range cap(done) {
		svc := f.svc
		if i%2 == 1 {
			svc = other.svc
		}
		go func() {
			_, err := svc.SearchSeason(t.Context(), f.manager, ep(1+i%3))
			done <- err
		}()
	}
	for range cap(done) {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if n := f.searched.Load() + other.searched.Load(); n != 1 {
		t.Errorf("%d searches", n)
	}
}

// The season's row goes once nobody keeps an episode of it, an episode's with
// its keep.
func TestSeasonPrune(t *testing.T) {
	f := newSeasonFixture(t)
	f.press(1)
	rows := func() (seasons, episodes int) {
		check(t, f.db.QueryRowContext(t.Context(), `SELECT (SELECT COUNT(*) FROM keep_season_searches),(SELECT COUNT(*) FROM keep_season_candidates)`).Scan(&seasons, &episodes))
		return seasons, episodes
	}
	f.clock.db = f.clock.db.Add(candidateWindow + time.Second)
	pruneAll(t, f.s)
	if a, b := rows(); a != 1 || b != 3 {
		t.Fatalf("a kept season: %d, %d", a, b)
	}
	must(f.db.ExecContext(t.Context(), `DELETE FROM keep_titles`))
	if a, b := rows(); a != 1 || b != 0 {
		t.Fatalf("after the keeps: %d, %d", a, b)
	}
	pruneAll(t, f.s)
	if a, b := rows(); a != 0 || b != 0 {
		t.Errorf("pruned: %d, %d", a, b)
	}
}

// Before the step both calls say that Keep is upgrading and search nothing,
// and a pick from a title's own list works. A restored backup has the lists,
// and a season pick with its mark.
func TestSeasonUpgradeAndRestore(t *testing.T) {
	ctx := t.Context()
	db := must(store.OpenMemory(store.WithMigrationCeiling(ctx, map[string]int{"keep": seasonStep - 1})))
	defer db.Close()
	must(db.ExecContext(ctx, pinsTable))
	f := &seasonFixture{T: t, db: db, clock: &testClock{t: testEpoch, db: testEpoch}, manager: actor(2, "sources.manage"), kept: map[int]Keep{}, titles: map[core.RatingKey]*core.Title{}}
	f.s = f.clock.store(db)
	f.service(f.s)
	f.review = f.packAndSingles
	for n := 1; n <= 2; n++ {
		f.titles[ep(n)] = &core.Title{Key: ep(n), Type: core.TypeEpisode, Season: 1, Episode: n, Released: testEpoch.AddDate(-1, 0, 0)}
		f.keep(n)
	}
	f.svc.Review = func(context.Context, *core.Title, string) (core.KeepReview, error) {
		return core.KeepReview{Eligible: []core.Release{singleRow(12, 2)}}, nil
	}
	if _, err := f.svc.SeasonCandidates(ctx, f.manager, ep(1)); !errors.Is(err, ErrPending) {
		t.Fatal(err)
	}
	if _, err := f.svc.SearchSeason(ctx, f.manager, ep(1)); !errors.Is(err, ErrPending) || f.searched.Load() != 0 {
		t.Fatal(err)
	}
	f.waits(1)
	f.waits(2)
	must(f.svc.Pick(ctx, f.manager, ep(2), must(f.svc.SearchCandidates(ctx, f.manager, ep(2))).Eligible[0].Token))
	if store.DialectOf(db) == store.Postgres {
		db.SetMaxIdleConns(0)
		db.SetMaxIdleConns(2)
	}
	check(t, store.Migrate(ctx, db))
	stored := f.press(1)
	if stored.State != CandidatesReady {
		t.Fatalf("after the step %+v", stored)
	}
	var dump bytes.Buffer
	check(t, store.ExportLogical(ctx, db, &dump))
	dst := store.OpenTest(t)
	must(dst.ExecContext(ctx, pinsTable))
	check(t, store.ImportLogical(ctx, dst, &dump))
	f.s = f.clock.store(dst)
	f.service(f.s)
	if got := f.press(1); !reflect.DeepEqual(got, stored) || f.searched.Load() != 1 {
		t.Fatalf("restored %+v\nwant %+v, %d searches", got, stored, f.searched.Load())
	}
	must(f.svc.Pick(ctx, f.manager, ep(1), stored.Eligible[0].Token))
	dump.Reset()
	check(t, store.ExportLogical(ctx, dst, &dump))
	again := store.OpenTest(t)
	must(again.ExecContext(ctx, pinsTable))
	check(t, store.ImportLogical(ctx, again, &dump))
	jobs := must(f.clock.store(again).Jobs(ctx, f.kept[1].ID))
	if p, ok := ParsePick(jobs[len(jobs)-1].ResumeRelease); !ok || !p.Season {
		t.Errorf("restored pick %+v", p)
	}
}
