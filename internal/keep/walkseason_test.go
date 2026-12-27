package keep

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/vault"
)

// seasonList has a person search for seasons, and does what the two loops of the leader do
// for that, one step at a time.
type seasonList struct {
	*household
	walks *Walks
	told  int
	lists []bool // for each search whether it was marked as one of a list
}

func newSeasonList(h *household) *seasonList {
	l := &seasonList{household: h}
	h.svc.StoredTitle = h.svc.CatalogTitle
	review := h.svc.ReviewSeason
	h.svc.ReviewSeason = func(ctx context.Context, of []core.KeepSeasonEpisode, use func(core.KeepSeasonReview) error) error {
		l.lists = append(l.lists, core.ListSearch(core.WithIndexerPurpose(core.WithKeptBackground(ctx), core.IndexerPurposeKeep)))
		return review(ctx, of, use)
	}
	l.walks = &Walks{Service: h.svc, Told: func() { l.told++ }}
	return l
}

func (l *seasonList) search(titles ...WalkTitle) {
	l.t.Helper()
	_, _, err := l.svc.SearchTitles(l.t.Context(), actor(1, "sources.manage"), SearchMany, titles)
	check(l.t, err)
}

// season has the season that has its turn searched. It says which title a job was begun
// for instead.
func (l *seasonList) season() (job core.RatingKey, did bool) {
	l.t.Helper()
	j, ok, err := l.walks.Next(l.t.Context())
	check(l.t, err)
	if ok {
		return must(l.s.Job(l.t.Context(), j.ID)).TitleKey, false
	}
	did, err = l.walks.Season(l.t.Context())
	check(l.t, err)
	return 0, did
}

// begins has the list begin the turn of its next season.
func (l *seasonList) begins() {
	l.t.Helper()
	_, _, err := l.walks.Next(l.t.Context())
	check(l.t, err)
}

func (l *seasonList) walk() Walk { return must(l.s.walk(l.t.Context(), SearchMany)) }

// A season has one search for all that it misses, at once whatever Keep has planned for
// it. What that finds is taken by the season's own turn, without a wait for a person. The
// next title follows when the search has ended.
func TestSeasonOfAList(t *testing.T) {
	h := newHousehold(t)
	h.offers = func(core.ListedEpisode) string { return "" }
	h.keep(1, 3, 2)
	h.days(12) // both were searched as often as Keep does it by itself
	before := len(h.searches)
	h.offers = func(e core.ListedEpisode) string { return "pack:2*" }
	l := newSeasonList(h)
	show := core.ShowKey(1)
	l.search(WalkTitle{show, 1}, WalkTitle{show, 2})
	if _, did := l.season(); !did || l.told != 1 || !slices.Equal(h.searches[before:], []string{"1/1"}) || !slices.Equal(l.lists, []bool{true}) {
		t.Fatalf("the first turn: %v, told %d times, %v, %v", did, l.told, h.searches[before:], l.lists)
	}
	if w := l.walk(); w.Searched != 1 || w.Began != 1 || w.Left() != 1 {
		t.Errorf("after the first %+v", w)
	}
	h.work()
	if n := h.missing(); n != 2 {
		t.Errorf("%d are missing after the first season: %v", n, h.sent)
	}
	h.offers = func(core.ListedEpisode) string { return "" }
	if _, did := l.season(); !did {
		t.Error("the second season had no turn")
	}
	l.season()
	if w := l.walk(); w.Searched != 2 || w.Began != 1 || w.Ended.IsZero() || !slices.Equal(h.searches[before:], []string{"1/1", "1/2"}) {
		t.Errorf("the end %+v, searched %v", w, h.searches[before:])
	}
	events := must(h.svc.TitleHistory(t.Context(), Principal{ID: 1, Owner: true}, show))
	if n := len(slices.DeleteFunc(events, func(e HistoryEvent) bool { return e.Event != EventSeasonSearched })); n < 2 {
		t.Errorf("%d searches in the history", n)
	}
}

// Nothing is searched whose answers would be for nobody: a season is searched as one only
// for a show that has them taken, and whose sources have torrents. Else its episodes that
// are out go one by one, as do those that cannot be searched by season.
func TestSeasonOfAListGoesByEpisodes(t *testing.T) {
	show := core.ShowKey(1)
	for _, tc := range []struct {
		name   string
		change func(*household)
		passed Passed
	}{
		{"nothing is added for the show by itself", func(h *household) {
			must(h.db.ExecContext(t.Context(), `UPDATE keep_titles SET monitor='{"seasons":"all","auto":false}' WHERE scope='show'`))
		}, ""},
		{"its profile has no source of torrents", func(h *household) { h.without = map[string]bool{"tv": true} }, ""},
		{"it goes by date", func(h *household) { h.svc.Season = func(*core.Title) (int, bool) { return 0, false } }, ""},
		{"nobody can tell what would be better than its copies", func(h *household) { h.work() }, PassedUnknown},
		{"none is out yet", func(h *household) {
			for key, e := range h.episode {
				e.AirDate = h.clock.db.AddDate(1, 0, 0)
				h.episode[key] = e
			}
		}, PassedUnwanted},
		{"it is not kept any more", func(h *household) {
			must(h.db.ExecContext(t.Context(), `DELETE FROM keep_titles`))
		}, PassedUnwanted},
		{"it was searched just now", func(h *household) {
			must(h.svc.SearchSeason(t.Context(), actor(1, "sources.manage"), core.EpisodeKey(1, 1, 1)))
			h.searches = nil
		}, PassedRecent},
	} {
		h := newHousehold(t)
		h.keep(1, 2)
		h.airs(1, 1, 3, h.clock.db.AddDate(0, 0, 9))
		tc.change(h)
		searches := len(h.searches)
		l := newSeasonList(h)
		l.search(WalkTitle{show, 1})
		if _, did := l.season(); !did || len(h.searches) != searches {
			t.Errorf("%s: %v, searched %v", tc.name, did, h.searches[searches:])
		}
		w := l.walk()
		if tc.passed != "" {
			if !maps.Equal(w.Passed, map[Passed]int{tc.passed: 1}) || w.Total != 1 || w.Left() != 0 {
				t.Errorf("%s: %+v", tc.name, w)
			}
			continue
		}
		if w.Total != 2 || w.Left() != 2 {
			t.Errorf("%s: %+v", tc.name, w)
		}
		if key, _ := l.season(); key != core.EpisodeKey(1, 1, 1) {
			t.Errorf("%s: the next is %d", tc.name, key)
		}
	}
}

// A season for which no source answered waits by itself, by the same rule as a film
// (silences), and another one goes on. One that is cut off, or that cannot be read, is tried
// again in a moment; the second is passed over in the end.
func TestSeasonOfAListIsNotAnswered(t *testing.T) {
	for _, tc := range silences {
		h := newHousehold(t)
		h.keep(1, 2)
		h.keep(2, 2)
		l := newSeasonList(h)
		review := handed(l.walks.Service.ReviewSeason)
		l.walks.Service.ReviewSeason = handedOn(func(ctx context.Context, of []core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) {
			if h.episode[of[0].Title.Key].Key.Parent() != core.SeasonKey(1, 1) {
				return review(ctx, of)
			}
			tc.note(ctx, h.clock.db)
			found, err := review(core.WithListSearch(context.WithoutCancel(t.Context())), of)
			for i := range found {
				found[i].Answers, found[i].Eligible = nil, nil
			}
			return found, err
		})
		l.search(WalkTitle{core.ShowKey(1), 1}, WalkTitle{core.ShowKey(2), 1})
		began := h.clock.db
		turn := func(season string) {
			t.Helper()
			before := len(h.searches)
			_, did := l.season()
			if _, at := l.walks.More(); !did && at.Equal(l.walks.pause) { // after so many turns
				h.clock.db = at
				_, did = l.season()
			}
			if !did || !slices.Equal(h.searches[before:], []string{season}) {
				t.Fatalf("%s: %v searched %v, want %s", tc.name, did, h.searches[before:], season)
			}
		}
		for n, wait := range tc.waits {
			if turn("1/1"); n == 0 {
				turn("2/1")
			}
			if _, did := l.season(); did {
				t.Fatalf("%s: it goes on at once", tc.name)
			}
			if _, at := l.walks.More(); at.Sub(h.clock.db) != wait {
				t.Errorf("%s: waits %v after turn %d, want %v", tc.name, at.Sub(h.clock.db), n+1, wait)
			}
			h.clock.db = h.clock.db.Add(wait)
		}
		for tc.passed == "" && h.clock.db.Sub(began) < walkSilent {
			turn("1/1")
			l.season()
			_, h.clock.db = l.walks.More()
		}
		turn("1/1")
		if w := l.walk(); !maps.Equal(w.Passed, map[Passed]int{cmp.Or(tc.passed, PassedSilent): 1}) {
			t.Errorf("%s: %+v", tc.name, w)
		}
	}
	stopped := newHousehold(t)
	stopped.keep(1, 2)
	cut := newSeasonList(stopped)
	ctx, stop := context.WithCancel(t.Context())
	review := cut.walks.Service.ReviewSeason
	cut.walks.Service.ReviewSeason = func(context.Context, []core.KeepSeasonEpisode, func(core.KeepSeasonReview) error) error {
		stop()
		return ctx.Err()
	}
	cut.search(WalkTitle{core.ShowKey(1), 1})
	cut.begins()
	if did, err := cut.walks.Season(ctx); did || !errors.Is(err, context.Canceled) {
		t.Fatalf("cut off: %v, %v", did, err)
	}
	cut.walks = &Walks{Service: cut.svc}
	cut.walks.Service.ReviewSeason = review
	if _, did := cut.season(); !did || cut.walk().Searched != 1 || cut.walk().Began != 1 {
		t.Errorf("after a server stopped: %v, %+v", did, cut.walk())
	}

	h := newHousehold(t)
	h.keep(1, 2)
	l := newSeasonList(h)
	broken := errors.New("the catalogue cannot be read")
	l.walks.Service.EpisodeNumbers = func(context.Context, core.RatingKey) (map[core.RatingKey]core.EpisodeNumber, error) {
		return nil, broken
	}
	l.search(WalkTitle{core.ShowKey(1), 1})
	for n := range walkTries {
		if _, _, err := l.walks.Next(t.Context()); err != nil {
			t.Fatal(err)
		}
		if did, err := l.walks.Season(t.Context()); !did || !errors.Is(err, ErrSearchFailed) {
			t.Fatalf("try %d: %v, %v", n+1, did, err)
		}
		h.clock.db = h.clock.db.Add(walkRetry)
	}
	if w := l.walk(); !maps.Equal(w.Passed, map[Passed]int{PassedFailed: 1}) || len(h.searches) != 0 {
		t.Errorf("%+v, searched %v", w, h.searches)
	}
}

// The list is stopped while a season is searched, or before the loop came to it: nothing
// is counted, and no search begins. A new leader goes on with the season that had its turn.
func TestSeasonOfAStoppedList(t *testing.T) {
	h := newHousehold(t)
	h.keep(1, 2, 2)
	l := newSeasonList(h)
	person := actor(1, "sources.manage")
	show := core.ShowKey(1)
	stop := func() { check(t, h.svc.StopWalk(t.Context(), person, SearchMany)) }
	l.search(WalkTitle{show, 1})
	l.begins()
	stop()
	if did, err := l.walks.Season(t.Context()); !did || err != nil || len(h.searches) != 0 {
		t.Errorf("stopped before: %v, %v, %v", did, err, h.searches)
	}
	l.search(WalkTitle{show, 2})
	l.begins()
	l.walks = &Walks{Service: l.walks.Service} // the next leader's
	review := l.walks.Service.ReviewSeason
	l.walks.Service.ReviewSeason = func(ctx context.Context, of []core.KeepSeasonEpisode, use func(core.KeepSeasonReview) error) error {
		stop()
		return review(ctx, of, use)
	}
	if _, did := l.season(); !did || len(h.searches) != 1 {
		t.Errorf("stopped meanwhile: %v, %v", did, h.searches)
	}
	if w := l.walk(); w.Searched != 0 || w.Ended.IsZero() || w.Total != 1 {
		t.Errorf("%+v", w)
	}
}

// The one search of a season is for better copies too, of the episodes for which a Search
// would look for one: each gets an upgrade that has its answer already. A copy that is what
// its profile wants, one that a person chose and one that nothing better was found for stay
// as they are. A season without any of the first is passed over, and nobody is asked.
func TestSeasonOfAListForBetterCopies(t *testing.T) {
	show := core.ShowKey(1)
	for _, tc := range []struct {
		name     string
		target   map[int]core.KeepTargetState // by episode; below for the others
		picked   []int
		blocked  []int // the better one is
		missing  bool  // the last episode misses its copy
		better   []int
		upgrades []int
		passed   Passed
	}{
		{name: "all", better: []int{1, 2, 3}, upgrades: []int{1, 2, 3}},
		{name: "some", target: map[int]core.KeepTargetState{1: core.KeepTargetReached}, picked: []int{2}, better: []int{1, 2, 3, 4}, upgrades: []int{3, 4}},
		{name: "nothing better", better: nil},
		{name: "a person blocked some", better: []int{1, 2, 3}, blocked: []int{1, 3}, upgrades: []int{2}},
		{name: "beside one that is missing", missing: true, better: []int{1, 2, 4}, upgrades: []int{1, 2}},
		{name: "none", target: map[int]core.KeepTargetState{1: core.KeepTargetReached, 2: core.KeepTargetReached, 3: core.KeepTargetReached, 4: core.KeepTargetReached}, better: []int{1}, passed: PassedTarget},
		{name: "all are chosen", picked: []int{1, 2, 3, 4}, better: []int{1}, passed: PassedChosen},
		{name: "off", target: map[int]core.KeepTargetState{1: core.KeepTargetOff, 2: core.KeepTargetOff, 3: core.KeepTargetOff, 4: core.KeepTargetOff}, better: []int{1}, passed: PassedOff},
	} {
		h := newHousehold(t)
		if h.keep(1, 4); tc.missing {
			h.offers = func(e core.ListedEpisode) string {
				if e.Episode == 4 {
					return ""
				}
				return fmt.Sprintf("e%d:2", e.Episode)
			}
		}
		h.work()
		nameTables(t, h.db)
		// Its copies are there to play.
		must(vault.Open(t.Context(), vault.Options{Dir: t.TempDir(), DB: h.db}))
		must(h.db.ExecContext(t.Context(), `UPDATE keep_holds SET vault_key='bt:'||content_key`))
		must(h.db.ExecContext(t.Context(), `INSERT INTO vault_releases(key,kind,name,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,private,profile_fp,info)
 SELECT vault_key,'torrent','n','t',0,0,0,0,0,0,'',0,0,1,'','',0,0,0,'','{}' FROM keep_holds`))
		must(h.db.ExecContext(t.Context(), `UPDATE keep_bindings SET payload_crc=1 WHERE hold_id IS NOT NULL`))
		must(h.db.ExecContext(t.Context(), `UPDATE keep_routes SET selection=?`, string(must(json.Marshal(Selection{All: true})))))
		check(t, h.s.RememberAccount(t.Context(), "rd", "a", "a", func() bool { return true }))
		h.s.IndexList(func() ListAccounts { return ListAccounts{Configured: h.inUse()} })
		for _, n := range tc.picked {
			must(h.db.ExecContext(t.Context(), `UPDATE keep_bindings SET bound_by='pick' WHERE keep_id=?`, h.of(1, 1, n).ID))
		}
		h.svc.Target = func(title *core.Title, _, _ string) (core.KeepTarget, error) {
			return core.KeepTarget{State: cmp.Or(tc.target[title.Episode], core.KeepTargetBelow)}, nil
		}
		h.offers = func(e core.ListedEpisode) string { return fmt.Sprintf("other%d:2 good%d:1", e.Episode, e.Episode) }
		h.s.SetRepairs(RepairEnv{Refused: func(key core.RatingKey, r core.Release, _ time.Time) bool {
			return slices.ContainsFunc(tc.blocked, func(n int) bool {
				return key == core.EpisodeKey(1, 1, n) && h.names[r.InfoHash] == fmt.Sprintf("good%d", n)
			})
		}})
		l := newSeasonList(h)
		review := handed(h.svc.ReviewSeason)
		l.walks.Service.ReviewSeason = handedOn(func(ctx context.Context, of []core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) {
			found, err := review(ctx, of)
			for i, r := range found {
				if n := of[i].Title.Episode; slices.Contains(tc.better, n) {
					r.Eligible[1].Name = fmt.Sprintf("Harbour.S01E%02d.2160p.WEB.H265-GRP", n)
				}
			}
			return found, err
		})
		l.walks.Better = func(_ *core.Title, _ string, _, candidate core.KeepCopy) (core.KeepComparison, error) {
			return core.KeepComparison{Better: strings.Contains(candidate.Name, "2160p")}, nil
		}
		searches := len(h.searches)
		l.search(WalkTitle{show, 1})
		if _, did := l.season(); !did {
			t.Fatalf("%s: no turn", tc.name)
		}
		w := l.walk()
		if tc.passed != "" {
			if !maps.Equal(w.Passed, map[Passed]int{tc.passed: 1}) || len(h.searches) != searches {
				t.Errorf("%s: %+v, searched %v", tc.name, w, h.searches[searches:])
			}
			continue
		}
		var upgrades []int
		for n := 1; n <= 4; n++ {
			for _, j := range activeJobs(t, h.s, h.of(1, 1, n)) {
				if j.Kind != JobUpgrade {
					continue
				}
				upgrades = append(upgrades, n)
				if picks, ok := j.Answer(); !ok || !j.OfList() || len(picks) != 1 || h.names[picks[0].Content] != fmt.Sprintf("good%d", n) {
					t.Errorf("%s: the upgrade of %d has %+v", tc.name, n, picks)
				}
			}
		}
		if !slices.Equal(upgrades, tc.upgrades) || w.Searched != 1 || w.Began != min(1, len(tc.upgrades)) && !tc.missing || len(h.searches) != searches+1 {
			t.Errorf("%s: upgrades of %v, %+v, searched %v", tc.name, upgrades, w, h.searches[searches:])
		}
	}
}

// What a season's search brings for its episodes is what the Search of each would: also in
// a further version alone, where only NZBs were found, where the season's adds rest after
// many in vain, and for a season so long that it is ranked in parts.
func TestSeasonOfAListIsForEveryEpisode(t *testing.T) {
	show := core.ShowKey(1)
	for _, tc := range []struct {
		name     string
		episodes int
		offers   string
		set      func(h *household, k Keep)
		nzbs     bool
		began    int
		alone    int    // go on one by one
		has      string // after the season's own turn
	}{
		{name: "a pack", episodes: 2, offers: "pack:2*", began: 1, has: "auto pack 2"},
		{name: "only a further version", episodes: 2, offers: "pack:2*", set: func(h *household, k Keep) { h.versions(k, Version{"uhd", "4K"}) }, began: 1, has: "auto nothing 2, uhd pack 2"},
		{name: "only NZBs", episodes: 2, offers: "nzb:2", nzbs: true, alone: 2, has: "auto nothing 2"},
		{name: "after ten in vain", episodes: 2, offers: "pack:2*", set: func(h *household, _ Keep) {
			must(h.db.ExecContext(t.Context(), `UPDATE keep_seasons SET misses=10,rests_until=?`, ms(h.clock.db.Add(6*24*time.Hour))))
		}, began: 1, has: "auto pack 2"},
		{name: "after ten in vain for a further version", episodes: 2, offers: "pack:2*", set: func(h *household, k Keep) {
			h.versions(k, Version{"uhd", "4K"})
			must(h.db.ExecContext(t.Context(), `UPDATE keep_seasons SET version_counts=?`, fmt.Sprintf(`[{"version":"uhd","misses":10,"restsUntil":%d}]`, ms(h.clock.db.Add(6*24*time.Hour)))))
		}, began: 1, has: "auto nothing 2, uhd pack 2"},
		{name: "a long season", episodes: seasonPart + 20, offers: "", has: fmt.Sprint("auto nothing ", seasonPart+20)},
	} {
		h := newHousehold(t)
		h.offers = func(core.ListedEpisode) string { return "" }
		k := h.keep(1, tc.episodes)
		h.days(12)
		if tc.set != nil {
			tc.set(h, k)
		}
		h.offers = func(core.ListedEpisode) string { return tc.offers }
		l := newSeasonList(h)
		review := handed(l.walks.Service.ReviewSeason)
		l.walks.Service.ReviewSeason = handedOn(func(ctx context.Context, of []core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error) {
			found, err := review(ctx, of)
			for i := range found {
				for n := range found[i].Eligible {
					if r := &found[i].Eligible[n]; tc.nzbs {
						r.Protocol, r.InfoHash, r.GUID, r.NZBURL = core.ProtocolUsenet, "", "g", "http://x.invalid/g"
					}
				}
			}
			return found, err
		})
		l.search(WalkTitle{show, 1})
		if _, did := l.season(); !did {
			t.Fatalf("%s: no turn", tc.name)
		}
		if w := l.walk(); w.Searched != 1 || w.Began != tc.began || w.Total != 1+tc.alone || w.Left() != tc.alone {
			t.Errorf("%s: %+v", tc.name, w)
		}
		if h.work(); h.has() != tc.has {
			t.Errorf("%s: %s, want %s", tc.name, h.has(), tc.has)
		}
	}
}

// The search of a season for a list is in no person's way. One that a person made comes
// first: its list of releases stays as long as they can choose from it. And a person can
// search at once after one for a list.
func TestSeasonOfAListGivesWay(t *testing.T) {
	show, person := core.ShowKey(1), actor(1, "sources.manage")
	for _, tc := range []struct {
		name   string
		ago    time.Duration // a person's search
		silent bool          // brought no answer
		passed Passed
		wait   time.Duration
	}{
		{name: "just searched", ago: time.Minute, passed: PassedRecent},
		{name: "somebody can still choose", ago: time.Hour, wait: candidateWindow - time.Hour},
		{name: "a person's found nothing, as no source answered", ago: time.Minute, silent: true, wait: seasonRest - time.Minute},
		{name: "long ago", ago: candidateWindow + time.Second},
	} {
		h := newHousehold(t)
		h.keep(1, 2)
		h.offers = func(core.ListedEpisode) string { return "" }
		h.days(12)
		h.offers = func(core.ListedEpisode) string { return "first:2*" }
		h.svc.StoredTitle = h.svc.CatalogTitle
		if tc.silent {
			h.answer, h.offers = core.SourceFailed, func(core.ListedEpisode) string { return "" }
		}
		if _, err := h.svc.SearchSeason(t.Context(), person, core.EpisodeKey(1, 1, 1)); err != nil && !tc.silent {
			t.Fatal(err)
		}
		h.answer = core.SourceAnswered
		h.clock.db = h.clock.db.Add(tc.ago)
		h.offers = func(core.ListedEpisode) string { return "second:2*" }
		lists := func() (out string) {
			check(t, h.db.QueryRowContext(t.Context(), `SELECT releases FROM keep_season_searches WHERE show_key=? AND season=1`, int64(show)).Scan(&out))
			return out
		}
		before, searches := lists(), len(h.searches)
		l := newSeasonList(h)
		l.search(WalkTitle{show, 1})
		l.season()
		l.begins()
		w := l.walk()
		_, at := l.walks.More()
		switch away := tc.passed != "" || tc.wait != 0; {
		case away && (len(h.searches) != searches || lists() != before):
			t.Errorf("%s: searched, or the person's list is gone", tc.name)
		case tc.passed != "" && !maps.Equal(w.Passed, map[Passed]int{tc.passed: 1}):
			t.Errorf("%s: %+v", tc.name, w)
		case tc.wait != 0 && at.Sub(h.clock.db) != tc.wait:
			t.Errorf("%s: waits %v, want %v", tc.name, at.Sub(h.clock.db), tc.wait)
		case !away:
			if w.Searched != 1 || lists() == before {
				t.Errorf("%s: %+v", tc.name, w)
			}
			// Now a person: no rest keeps them from it.
			searches = len(h.searches)
			if _, err := h.svc.SearchSeason(t.Context(), person, core.EpisodeKey(1, 1, 1)); err != nil || len(h.searches) != searches+1 {
				t.Errorf("%s: a person searches: %v, %d searches", tc.name, err, len(h.searches)-searches)
			}
		}
	}
}

// Only who leads searches a season for a list: one that has lost the lead begins none, and
// writes nothing of one that it has begun.
func TestSeasonOfAListIsTheLeaders(t *testing.T) {
	for _, during := range []bool{false, true} {
		h := newHousehold(t)
		h.keep(1, 2)
		l := newSeasonList(h)
		l.search(WalkTitle{core.ShowKey(1), 1})
		must(h.db.ExecContext(t.Context(), `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,1,'a',0)`))
		lose := func() { must(h.db.ExecContext(t.Context(), `UPDATE cluster_leader SET epoch=2,node_id='b'`)) }
		l.walks.Service.Store = h.s.AsLeader("a", 1)
		review := l.walks.Service.ReviewSeason
		l.walks.Service.ReviewSeason = func(ctx context.Context, of []core.KeepSeasonEpisode, use func(core.KeepSeasonReview) error) error {
			lose()
			return review(ctx, of, use)
		}
		if l.begins(); !during {
			lose()
		}
		if did, err := l.walks.Season(t.Context()); did || !errors.Is(err, ErrNotLeader) {
			t.Errorf("lost during the search %v: %v, %v", during, did, err)
		}
		var rows, lists int
		check(t, h.db.QueryRowContext(t.Context(), `SELECT COUNT(*),COUNT(CASE WHEN state='done' THEN 1 END) FROM keep_season_searches`).Scan(&rows, &lists))
		if rows != map[bool]int{true: 1}[during] || lists != 0 || l.walk().Left() != 1 {
			t.Errorf("lost during the search %v: %d searches, %d lists, %+v", during, rows, lists, l.walk())
		}
	}
}
