package keep

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// rows are the seasons that have a row, as "1 due" or "2 rests", with what they
// wait for.
func (w *showWorld) turns() (out []string) {
	w.t.Helper()
	check(w.t, w.s.each(w.t.Context(), `SELECT `+seasonColumns+` FROM keep_seasons WHERE show_key=? ORDER BY season`, func(rows *sql.Rows) error {
		st, err := scanSeason(rows)
		at := "rests"
		if st.lookAt.Equal(w.clock.db) {
			at = "due"
		} else if !st.lookAt.IsZero() {
			at = st.lookAt.Sub(w.clock.db).String()
		}
		if st.waits != "" {
			at += " " + st.waits
		}
		out = append(out, fmt.Sprint(st.season, " ", at))
		return err
	}, w.show.TitleKey))
	return out
}

// rest ends every look, with nothing to look for before something changes.
func (w *showWorld) rest() {
	w.t.Helper()
	w.exec(`UPDATE keep_seasons SET look_at=NULL,waits='release'`)
}

func (w *showWorld) wantTurns(name string, want ...string) {
	w.t.Helper()
	if got := w.turns(); !slices.Equal(got, want) {
		w.t.Errorf("%s: %q, want %q", name, got, want)
	}
}

// A pass has every season looked at that misses an episode, and no other.
func TestSeasonsAsked(t *testing.T) {
	w := newShowWorld(t, Policy{All: true, Specials: true}, 2, 2, 2)
	ctx := t.Context()
	w.list.Episodes = append([]core.ListedEpisode{{Key: sxe(0, 1), Season: 0, Episode: 1, AirDate: day(1)}}, w.list.Episodes...)
	w.at(sxe(3, 1)).AirDate, w.at(sxe(3, 2)).AirDate = w.clock.db.Add(5*time.Hour), w.clock.db.Add(50*time.Hour)
	w.pass(20)
	w.wantTurns("a new show", "1 due", "2 due")
	w.rest()
	w.hold(sxe(1, 1), sxe(1, 2), sxe(2, 1))
	w.clock.db = w.clock.db.Add(5 * time.Hour)
	w.pass(20)
	w.wantTurns("one aired", "1 rests release", "2 due", "3 due")
	w.rest()

	// A list of the season, whoever searched, on whatever server.
	season := seasonKey{w.show.TitleKey, 2}
	w.exec(`INSERT INTO keep_season_searches(show_key,season,search_id,started_at,state) VALUES(?,2,'a',1,?)`, season.show, SeasonSearching)
	woken := 0
	defer w.s.OnChange(func(context.Context) { woken++ })()
	check(t, w.s.finishSeason(ctx, season, "another", seasonEnd{}))
	w.wantTurns("a search another one replaced", "1 rests release", "2 rests release", "3 rests release")
	check(t, w.s.finishSeason(ctx, season, "a", seasonEnd{}))
	w.wantTurns("a search", "1 rests release", "2 due", "3 rests release")
	if woken != 1 {
		t.Errorf("woken %d times", woken)
	}
}

// What a person changes of a show starts its seasons over; the counts of the
// searches only when more is wanted, or another profile, than before.
func TestSeasonsStartOver(t *testing.T) {
	off, on, other := false, true, "4K"
	for _, tc := range []struct {
		name          string
		before        func(*showWorld)
		change        func(*showWorld)
		edited, count bool
	}{
		{"another profile", nil, func(w *showWorld) { w.change(ShowEdit{Profile: &other}) }, true, true},
		{"more seasons", nil, func(w *showWorld) { w.change(ShowEdit{Policy: &Policy{All: true}}) }, true, true},
		{"fewer seasons", nil, func(w *showWorld) { w.change(ShowEdit{Policy: &Policy{}}) }, false, false},
		{"no feeds", nil, func(w *showWorld) { w.change(ShowEdit{Feeds: &off}) }, false, false},
		{"nothing by itself", nil, func(w *showWorld) { w.change(ShowEdit{Auto: &off}) }, false, false},
		{"by itself again", func(w *showWorld) { w.change(ShowEdit{Auto: &off}) }, func(w *showWorld) { w.change(ShowEdit{Auto: &on}) }, true, true},
		{"an episode on", nil, func(w *showWorld) { w.choose(sxe(2, 1), choiceOn) }, true, false},
		{"an episode off", nil, func(w *showWorld) { w.choose(sxe(1, 1), choiceOff) }, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newShowWorld(t, Policy{Seasons: []int{1}}, 2, 2)
			w.pass(20)
			if tc.before != nil {
				tc.before(w)
			}
			k := w.find(sxe(1, 2))
			w.exec(`INSERT INTO keep_season_candidates(keep_id,title_key,show_key,season,keep_revision,binding_revision,profile,searches,searched_at,tries,tried_at) VALUES(?,?,?,1,1,1,'HD',3,5,1,6)`, k.ID, k.TitleKey, w.show.TitleKey)
			w.exec(`UPDATE keep_seasons SET edited_at=1,searched_at=5`)
			w.clock.db = w.clock.db.Add(time.Hour)
			tc.change(w)
			st := must(w.s.readSeason(t.Context(), seasonKey{w.show.TitleKey, 1}))
			wait := must(w.s.SeasonWaits(t.Context(), w.show.TitleKey, 1))
			if st.edited.Equal(w.clock.db) != tc.edited || st.searched.IsZero() != tc.count {
				t.Errorf("edited %s, searched %s", st.edited, st.searched)
			}
			w.exec(`INSERT INTO keep_season_searches(show_key,season,search_id,started_at,state) VALUES(?,1,'a',1,?)`, w.show.TitleKey, SeasonDone)
			wait = must(w.s.SeasonWaits(t.Context(), w.show.TitleKey, 1))
			if got := wait[k.TitleKey]; (got == SeasonWait{}) != tc.count {
				t.Errorf("counts %+v", got)
			}
		})
	}
}

// What a look writes stays, but not its time when somebody asked for another
// look since.
func TestSeasonChanged(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 1)
	w.pass(20)
	ctx, season := t.Context(), seasonKey{w.show.TitleKey, 1}
	st := must(w.s.readSeason(ctx, season))
	later := w.clock.db.Add(time.Hour)
	change := func(_ *Store, st *seasonState) error {
		st.lookAt, st.waits = later, "search"
		st.leads = append(st.leads, seasonLead{Job: 7, Content: hashA, Keeps: []int64{1, 2}, Made: 5})
		st.tried = append(st.tried, seasonTried{Content: hashB, End: EndRelease})
		return nil
	}
	check(t, w.s.changeSeason(ctx, st, change))
	w.wantTurns("written", "1 1h0m0s search")
	must(w.s.askSeason(ctx, season, w.clock.db))
	check(t, w.s.changeSeason(ctx, st, change))
	w.wantTurns("asked for meanwhile", "1 due")
	if st = must(w.s.readSeason(ctx, season)); len(st.leads) != 2 || len(st.tried) != 2 || st.leads[1].Job != 7 || !slices.Equal(st.leads[1].Keeps, []int64{1, 2}) || st.tried[1].End != EndRelease {
		t.Errorf("%+v", st)
	}
	if err := w.s.changeSeason(ctx, seasonState{seasonKey: seasonKey{w.show.TitleKey, 2}}, change); err != ErrNotFound {
		t.Error(err)
	}
}

func TestFewTried(t *testing.T) {
	var tried []seasonTried
	for i := range maxTried {
		tried = append(tried, seasonTried{Content: hashOf(i), End: EndRelease, Sent: []int64{int64(100 + i)}})
	}
	tried = append(tried, seasonTried{Content: "sent", End: EndAccount, Sent: []int64{999}}, seasonTried{Content: "not sent", End: EndEpisode}, seasonTried{Content: "ruled out", End: EndRelease})
	tried = fewTried(tried)
	has := func(content string) bool {
		return slices.ContainsFunc(tried, func(t seasonTried) bool { return t.Content == content })
	}
	if len(tried) != maxTried || has("not sent") || has("sent") || has("ruled out") || !has(hashOf(0)) {
		t.Errorf("%+v", tried)
	}
}

// The row outlives the show for a while, and is there when it is kept again.
func TestSeasonTurnPrune(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 1)
	w.pass(20)
	w.rest()
	for range 3 {
		w.clock.db = w.clock.db.Add(20 * 24 * time.Hour)
		w.pass(20)
		pruneAll(t, w.s)
	}
	w.wantTurns("kept", "1 due")
	w.stop()
	w.pass(20)
	w.clock.db = w.clock.db.Add(seasonAfter)
	pruneAll(t, w.s)
	if len(w.turns()) != 1 {
		t.Error("gone too soon")
	}
	w.clock.db = w.clock.db.Add(time.Millisecond)
	pruneAll(t, w.s)
	if len(w.turns()) != 0 {
		t.Error("still there")
	}
}
