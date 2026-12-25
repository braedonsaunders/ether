package keep

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// packs notes what the leader asks of the packs that a title was bound to: which
// episodes of a show are to be compared with which, those left out whose copy cannot be
// replaced (match.Sources.BetterEpisodes). says is what becomes of each.
func (w *copyHousehold) packs(says func(content string) (Filled, error)) *[]string {
	asked := &[]string{}
	w.binds = func(ctx context.Context, show int64, content string, keeps []int64) (map[int64]Filled, error) {
		out := map[int64]Filled{}
		var episodes []string
		var err error
		for _, id := range keeps {
			out[id] = FilledSkipped
			switch must(w.s.Refused(ctx, must(w.s.HeldCopies(ctx, []int64{id}))[0])) {
			case RefusedNow:
				out[id] = FilledWaits
				continue
			case RefusedEver:
				continue
			}
			if w.fails != nil {
				out[id] = Unjudged(&err, w.fails)
				continue
			}
			episodes = append(episodes, fmt.Sprint(must(w.s.Get(ctx, id)).TitleKey.Episode()))
			if says != nil {
				out[id], err = says(content)
			}
		}
		if len(episodes) == 0 {
			return out, nil
		}
		*asked = append(*asked, w.names[content]+": "+strings.Join(episodes, " "))
		return out, err
	}
	w.term()
	return asked
}

// ties has an episode bound to a torrent that Keep did not know, as an add would.
func (w *copyHousehold) ties(key core.RatingKey, what, name string) {
	w.t.Helper()
	w.has(key, name)
	w.names[hashOf(w.copies)] = what
	w.later(packSettles)
}

// The episodes with a copy are compared with a pack once one of them was bound to it,
// without a feed and without room or accounts for an add, while their show gets its
// episodes by itself. That is no upgrade of the day.
func TestPacksForTheOthers(t *testing.T) {
	no := false
	for _, tc := range []struct {
		name string
		do   func(w *copyHousehold, show Keep)
		want []string
	}{
		{"a pack", func(w *copyHousehold, _ Keep) { w.ties(core.EpisodeKey(1, 1, 2), "p", fourK) }, []string{"p: 1 3"}},
		{"one episode", func(w *copyHousehold, _ Keep) {
			w.ties(core.EpisodeKey(1, 1, 2), "e", "Series.Number1.S01E02.2160p.WEB.H264-GRP")
		}, nil},
		{"another season", func(w *copyHousehold, _ Keep) {
			w.ties(core.EpisodeKey(1, 1, 2), "p", "Series.Number1.S02.2160p.WEB.H264-GRP")
		}, nil},
		{"some episodes", func(w *copyHousehold, _ Keep) {
			w.ties(core.EpisodeKey(1, 1, 2), "p", "Series.Number1.S01E02-E03.2160p.WEB.H264-GRP")
		}, []string{"p: 3"}},
		{"picked for its title", func(w *copyHousehold, _ Keep) {
			w.ties(core.EpisodeKey(1, 1, 2), "p", fourK)
			w.exec(`UPDATE keep_bindings SET bound_by='pick' WHERE title_key=?`, int64(core.EpisodeKey(1, 1, 2)))
		}, nil},
		{"no adds, and no feeds", func(w *copyHousehold, show Keep) {
			w.adds, w.feeds = false, func() *Feeds { return nil }
			w.edit(show, ShowEdit{Feeds: &no})
			w.term()
			w.ties(core.EpisodeKey(1, 1, 2), "p", fourK)
		}, []string{"p: 1 3"}},
		{"not by itself", func(w *copyHousehold, show Keep) {
			w.edit(show, ShowEdit{Auto: &no})
			w.ties(core.EpisodeKey(1, 1, 2), "p", fourK)
		}, nil},
		{"one has work of its own", func(w *copyHousehold, _ Keep) {
			w.ties(core.EpisodeKey(1, 1, 2), "p", fourK)
			must(w.s.AddJob(w.t.Context(), Job{KeepID: must(w.s.Find(w.t.Context(), core.EpisodeKey(1, 1, 3), ScopeTitle, AutoSlot)).ID, Kind: JobAdd}))
		}, []string{"p: 1"}},
		{"two at once", func(w *copyHousehold, _ Keep) {
			w.ties(core.EpisodeKey(1, 1, 1), "p", fourK)
			w.ties(core.EpisodeKey(1, 1, 2), "q", "Series.Number1.S01.2160p.WEB.H264-TWO")
		}, []string{"p: 2 3", "q: 1 3"}},
	} {
		for _, anew := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, for a new leader %v", tc.name, anew), func(t *testing.T) {
				w := newCopyHousehold(t)
				show := w.keep(1, 3)
				for e := 1; e <= 3; e++ {
					w.has(core.EpisodeKey(1, 1, e), fmt.Sprintf(seriesIn, e, 1080))
				}
				asked := w.packs(nil)
				w.settles()
				w.later(packsFrom)
				tc.do(w, show)
				if anew {
					w.term()
				}
				if w.work(); !slices.Equal(*asked, tc.want) {
					t.Errorf("asked %q, want %q", *asked, tc.want)
				}
				w.later(packRetry)
				if w.work(); len(*asked) != len(tc.want) || len(w.sent) != 0 {
					t.Errorf("then asked %q, sent %v", *asked, w.sent)
				}
				if jobs, _ := w.upgrades(); len(jobs) != 0 {
					t.Errorf("upgrades %+v", jobs)
				}
				// Nor does a term ask again for what is older than it looks back.
				w.later(packsFrom)
				w.term()
				if w.work(); len(*asked) != len(tc.want) {
					t.Errorf("days later asked %q", *asked)
				}
			})
		}
	}
}

// Where releases can number the episodes otherwise no number in the pack's name leaves
// one out, nor for an episode whose own key has none: the ranking says it.
func TestPacksOfOtherNumbers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		others func(context.Context, core.RatingKey) (bool, error)
		want   []string
	}{
		{"as Ether does", func(context.Context, core.RatingKey) (bool, error) { return false, nil }, nil},
		{"otherwise", func(_ context.Context, show core.RatingKey) (bool, error) { return show == core.ShowKey(1), nil }, []string{"p: 1 3"}},
		{"nobody can tell", func(context.Context, core.RatingKey) (bool, error) { return false, errors.New("away") }, []string{"p: 1 3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCopyHousehold(t)
			w.keep(1, 3)
			for e := 1; e <= 3; e++ {
				w.has(core.EpisodeKey(1, 1, e), fmt.Sprintf(seriesIn, e, 1080))
			}
			asked := w.packs(nil)
			w.seasons.OtherNumbers = tc.others
			w.settles()
			w.ties(core.EpisodeKey(1, 1, 2), "p", "Series.Number1.S04.2160p.WEB.H264-GRP")
			if w.work(); !slices.Equal(*asked, tc.want) {
				t.Errorf("asked %q, want %q", *asked, tc.want)
			}
		})
	}
	allocated, _ := core.AllocatedKey(core.KindEpisode, 7)
	pack := core.Release{Info: core.ReleaseInfo{Seasons: []int{4}}}
	if !mayHave(pack, allocated, false, true) || mayHave(pack, allocated, false, false) {
		t.Error("an episode without numbers of its own")
	}
}

// A hold is read when it is a minute old, so that one with a lower number that is
// committed after it is not passed over; at the beginning of a term as well.
func TestPacksAreReadInOrder(t *testing.T) {
	for _, anew := range []bool{false, true} {
		t.Run(fmt.Sprintf("a new leader %v", anew), func(t *testing.T) {
			w := newCopyHousehold(t)
			w.keep(1, 3)
			for e := 1; e <= 3; e++ {
				w.has(core.EpisodeKey(1, 1, e), fmt.Sprintf(seriesIn, e, 1080))
			}
			asked := w.packs(nil)
			w.settles()
			second := core.EpisodeKey(1, 1, 2)
			w.has(second, fourK) // has the lower number, and is not seen yet
			low := hashOf(w.copies)
			w.names[low] = "low"
			w.exec(`UPDATE keep_holds SET protocol='hidden' WHERE content_key=?`, low)
			w.has(core.EpisodeKey(1, 1, 1), fourK)
			w.names[hashOf(w.copies)] = "high"
			if anew {
				w.term()
			}
			if wait := w.work(); len(*asked) != 0 || wait <= 0 || wait > packSettles {
				t.Fatalf("asked %q at once, again after %s", *asked, wait)
			}
			w.exec(`UPDATE keep_holds SET protocol='torrent' WHERE content_key=?`, low)
			w.later(packSettles)
			if w.work(); !slices.Equal(*asked, []string{"low: 1 3", "high: 2 3"}) {
				t.Errorf("asked %q", *asked)
			}
		})
	}
}

// Nothing is bound to a pack while titles are to be let go that have left their lists.
func TestNoPacksWhileTitlesLeave(t *testing.T) {
	w := newCopyHousehold(t)
	w.keep(1, 3)
	for e := 1; e <= 3; e++ {
		w.has(core.EpisodeKey(1, 1, e), fmt.Sprintf(seriesIn, e, 1080))
	}
	asked := w.packs(nil)
	w.settles()
	w.ties(core.EpisodeKey(1, 1, 2), "p", fourK)
	w.exec(`INSERT INTO keep_lists(id,source,policy,created_at) VALUES(1,'a:1','{}',0)`)
	w.exec(`INSERT INTO keep_list_titles(list_id,title_key,place,state) VALUES(1,?,0,'leaving')`, int64(core.MovieKey(9)))
	if !must(w.s.Departures(t.Context())) {
		t.Fatal("nothing leaves")
	}
	if w.work(); len(*asked) != 0 {
		t.Errorf("asked %q", *asked)
	}
	w.exec(`DELETE FROM keep_list_titles`)
	w.later(time.Minute)
	if w.work(); len(*asked) != 1 {
		t.Errorf("then asked %q", *asked)
	}
}

// What cannot be read is asked for once an hour for a day; what fails for good is told
// of and given up as well. A server that does not know upgrades is waited for.
func TestPacksThatCannotBeRead(t *testing.T) {
	broken := errors.New("broken")
	for _, tc := range []struct {
		name string
		says func(string) (Filled, error)
		want int
	}{
		{"unclear", func(string) (Filled, error) { return FilledUnclear, nil }, 25},
		{"an error", func(string) (Filled, error) { return FilledSkipped, broken }, 25},
		{"one cannot be judged", func(string) (Filled, error) { return FilledSkipped, &UnjudgedError{broken} }, 1},
		{"the show is gone", func(string) (Filled, error) { return FilledSkipped, ErrNotFound }, 1},
		{"absent", func(string) (Filled, error) { return FilledAbsent, nil }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCopyHousehold(t)
			w.keep(1, 2)
			for e := 1; e <= 2; e++ {
				w.has(core.EpisodeKey(1, 1, e), fmt.Sprintf(seriesIn, e, 1080))
			}
			asked := w.packs(tc.says)
			w.settles()
			w.ties(core.EpisodeKey(1, 1, 2), "p", fourK)
			turn := func() (wait time.Duration) {
				t.Helper()
				for range 100 {
					did, wait, err := w.seasons.Next(t.Context())
					if err != nil && !errors.Is(err, broken) {
						t.Fatal(err)
					}
					if !did {
						return wait
					}
				}
				t.Fatal("no end")
				return 0
			}
			w.older = true
			if turn(); len(*asked) != 0 {
				t.Error("asked beside an older server")
			}
			w.older = false
			for range 40 {
				w.later(packRetry)
				if wait := turn(); len(*asked) < tc.want && (wait <= 0 || wait > packRetry) {
					t.Fatalf("asked %d times, and again after %s", len(*asked), wait)
				}
			}
			if len(*asked) != tc.want {
				t.Errorf("asked %d times, want %d", len(*asked), tc.want)
			}
		})
	}
}

// Nor is an episode forgotten whose copy cannot be replaced for now. It holds up no
// other, and is given up when a term would not look back for the torrent any more.
func TestPacksWaitForWhatPasses(t *testing.T) {
	for _, o := range obstacles() {
		t.Run(o.name, func(t *testing.T) {
			w := newCopyHousehold(t)
			w.keep(1, 3)
			var third Keep
			for e := 1; e <= 3; e++ {
				third = w.has(core.EpisodeKey(1, 1, e), fmt.Sprintf(seriesIn, e, 1080))
			}
			asked := w.packs(nil)
			w.settles()
			o.begin(w, third, 3)
			w.ties(core.EpisodeKey(1, 1, 2), "p", fourK)
			want := []string{"p: 1"}
			if o.all {
				want = nil
			}
			for range 3 {
				if w.work(); !slices.Equal(*asked, want) {
					t.Fatalf("asked %q, want %q", *asked, want)
				}
				w.later(packRetry)
			}
			o.end(w, third, 3)
			switch {
			case o.all:
				want = []string{"p: 1 3"}
			case !o.ever:
				want = append(want, "p: 3")
			}
			w.later(packRetry)
			if w.work(); !slices.Equal(*asked, want) || len(w.seasons.packs.due) != 0 {
				t.Errorf("after it asked %q, want %q; %d wait", *asked, want, len(w.seasons.packs.due))
			}
		})
	}
	w := newCopyHousehold(t)
	w.keep(1, 2)
	for e := 1; e <= 2; e++ {
		w.has(core.EpisodeKey(1, 1, e), fmt.Sprintf(seriesIn, e, 1080))
	}
	w.packs(nil)
	w.settles()
	obstacles()[0].begin(w, Keep{}, 0)
	w.ties(core.EpisodeKey(1, 1, 2), "p", fourK)
	for h := time.Duration(0); h <= packsFrom; h += packRetry {
		if w.work(); h < packsFrom && len(w.seasons.packs.due) != 1 {
			t.Fatalf("%d wait after %s", len(w.seasons.packs.due), h)
		}
		w.later(packRetry)
	}
	if len(w.seasons.packs.due) != 0 {
		t.Error("it waits for good")
	}
}

// A page of a show that cannot be read for a day is passed over, and the next one has
// its turn.
func TestPackPageIsPassedOver(t *testing.T) {
	w := newCopyHousehold(t)
	const episodes = BindMost + 3
	w.keep(1, episodes)
	for e := 1; e <= episodes; e++ {
		w.has(core.EpisodeKey(1, 1, e), fmt.Sprintf(seriesIn, e, 1080))
	}
	var pages []int
	w.binds = func(_ context.Context, _ int64, _ string, keeps []int64) (map[int64]Filled, error) {
		pages = append(pages, len(keeps))
		out := map[int64]Filled{}
		if len(keeps) == BindMost {
			out[keeps[7]] = FilledUnclear
		}
		return out, nil
	}
	w.term()
	w.settles()
	w.ties(core.EpisodeKey(1, 1, 1), "p", fourK)
	for range 40 {
		w.work()
		w.later(packRetry)
	}
	if want := append(slices.Repeat([]int{BindMost}, 25), episodes-1-BindMost); !slices.Equal(pages, want) {
		t.Errorf("asked for pages of %v, want %v", pages, want)
	}
}

// A long show is gone through in pages. Of thousands of torrents that are new at once,
// a page is read in one turn, and a season that is due comes before the next one.
func TestPacksInPages(t *testing.T) {
	w := newCopyHousehold(t)
	const episodes = BindMost + 10
	w.keep(1, episodes)
	for e := 1; e <= episodes; e++ {
		w.has(core.EpisodeKey(1, 1, e), fmt.Sprintf(seriesIn, e, 1080))
	}
	asked := w.packs(nil)
	w.settles()
	w.ties(core.EpisodeKey(1, 1, 5), "p", fourK)
	if w.work(); len(*asked) != 2 || len(strings.Fields((*asked)[0])) != 1+BindMost || len(strings.Fields((*asked)[1])) != 1+episodes-1-BindMost {
		t.Fatalf("asked %q", *asked)
	}
	for _, anew := range []bool{false, true} {
		const holds = 10 * packPage
		w.exec(`WITH RECURSIVE n(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM n WHERE n<` + fmt.Sprint(holds) + `) INSERT INTO keep_holds(protocol,content_key,name,created_at) SELECT 'torrent','many` + fmt.Sprint(anew) + `'||n,'Another.S01.1080p',` + fmt.Sprint(ms(w.clock.db.Add(-packSettles))) + ` FROM n`)
		if anew {
			w.term()
		}
		turns, most := 0, int64(0)
		for did := true; did; turns++ {
			ctx, stats := store.WithQueryStats(t.Context())
			var err error
			did, _, err = w.seasons.Next(ctx)
			check(t, err)
			most = max(most, stats.MaxRows())
			if turns == 3 { // a season is due meanwhile, and is seen to at once
				w.exec(`UPDATE keep_seasons SET look_at=?,marks=marks+1`, ms(w.clock.db))
			}
			if turns == 4 && must(w.s.readSeason(t.Context(), seasonKey{core.ShowKey(1), 1})).lookAt.Equal(w.clock.db) {
				t.Error("the season waits for the torrents")
			}
		}
		if turns < 10 || turns > 30 || most > packPage {
			t.Errorf("a new leader %v: %d turns, %d rows at once", anew, turns, most)
		}
	}
	if len(*asked) != 4 { // the new leader asks for its two pages once more
		t.Errorf("asked %q", *asked)
	}
}
