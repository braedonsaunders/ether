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
		name        string
		before      func(*showWorld)
		change      func(*showWorld)
		anew, count bool // what was read and counted is forgotten, and the searches
	}{
		{"another profile", nil, func(w *showWorld) { w.change(ShowEdit{Profile: &other}) }, true, true},
		{"more seasons", nil, func(w *showWorld) { w.change(ShowEdit{Policy: &Policy{All: true}}) }, true, true},
		{"fewer seasons", nil, func(w *showWorld) { w.change(ShowEdit{Policy: &Policy{}}) }, false, false},
		{"no feeds", nil, func(w *showWorld) { w.change(ShowEdit{Feeds: &off}) }, false, false},
		{"nothing by itself", nil, func(w *showWorld) { w.change(ShowEdit{Auto: &off}) }, false, false},
		{"by itself again", func(w *showWorld) { w.change(ShowEdit{Auto: &off}) }, func(w *showWorld) { w.change(ShowEdit{Auto: &on}) }, true, true},
		{"left, and back as it was", func(w *showWorld) {
			w.exec(`UPDATE keep_reasons SET reason=?,source='1' WHERE keep_id=?`, ReasonLeft, w.show.ID)
		}, func(w *showWorld) {
			svc := Service{Store: w.s, ProfileFor: func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil }}
			must(svc.KeepShow(w.t.Context(), keeper, w.show.TitleKey, &Policy{Seasons: []int{1}}))
		}, true, true},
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
			w.exec(`UPDATE keep_seasons SET look_at=NULL,waits='release',searched_at=5,misses=10,rests_until=?,reads='[{"content":"h","until":9}]',sends=?`, ms(w.clock.db.Add(time.Hour)),
				`[{"content":"a","refused":true,"keeps":[1],"keepsUntil":9},{"content":"b","until":7,"account":true}]`)
			marks := must(w.s.readSeason(t.Context(), seasonKey{w.show.TitleKey, 1})).marks
			w.clock.db = w.clock.db.Add(time.Hour)
			tc.change(w)
			st := must(w.s.readSeason(t.Context(), seasonKey{w.show.TitleKey, 1}))
			if anew := len(st.reads) == 0; anew != tc.anew || (st.misses == 0) != anew || st.rests.IsZero() != anew || (len(st.sends[0].Keeps) == 0) != anew || st.searched.IsZero() != tc.count {
				t.Errorf("%+v", st)
			}
			if st.marks == marks || !st.lookAt.Equal(w.clock.db) || !st.sends[0].Refused || st.sends[1].Until != 7 {
				t.Errorf("not looked at again, or too much forgotten: %+v", st)
			}
			w.exec(`INSERT INTO keep_season_searches(show_key,season,search_id,started_at,state) VALUES(?,1,'a',1,?)`, w.show.TitleKey, SeasonDone)
			wait := must(w.s.SeasonWaits(t.Context(), w.show.TitleKey, 1))
			if got := wait[k.TitleKey]; (got == SeasonWait{}) != tc.count {
				t.Errorf("counts %+v", got)
			}
		})
	}
}

// What a look decided is written only while the season is as the look read it.
func TestSeasonChanged(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 1)
	w.pass(20)
	ctx, season := t.Context(), seasonKey{w.show.TitleKey, 1}
	st := must(w.s.readSeason(ctx, season))
	later := w.clock.db.Add(time.Hour)
	st.lookAt, st.waits, st.searched, st.newest, st.rests, st.misses, st.known = later, "search", later, later, later, 7, []int64{4, 5}
	st.leads = []seasonLead{{Job: 7, Content: hashA, Keeps: []int64{1, 2}}}
	st.sends = []seasonSend{{Content: hashB, Refused: true, Until: 5, Account: true, Keeps: []int64{3}, KeepsUntil: 6}}
	st.reads = []seasonRead{{Content: hashA, Useless: true, Keeps: []int64{3}, Unclear: 2, Until: 9}}
	if !must(w.s.writeSeason(ctx, st)) {
		t.Fatal("not written")
	}
	if got := must(w.s.readSeason(ctx, season)); fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", st) {
		t.Errorf("%+v, want %+v", got, st)
	}
	must(w.s.askSeason(ctx, season, w.clock.db))
	want := must(w.s.readSeason(ctx, season))
	st.waits, st.leads, st.misses = "due", nil, 0
	if must(w.s.writeSeason(ctx, st)) {
		t.Error("written over what somebody asked for since")
	}
	if got := must(w.s.readSeason(ctx, season)); fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
		t.Errorf("%+v, want %+v", got, want)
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

// When a new list has the readings of the seasons start over: once a number is
// another episode's, or an episode has another number, also in the order of the
// same provider.
func TestListRenumbers(t *testing.T) {
	was := memberRow{key: sxe(1, 1), id: "tvdb:1", season: 1, episode: 1}
	for _, tc := range []struct {
		name string
		by   core.MetadataSourceID
		now  memberRow
		want bool
	}{
		{"another date", core.MetadataTVDB, memberRow{key: was.key, id: was.id, season: 1, episode: 1, airsAt: 7}, false},
		{"a new one", core.MetadataTVDB, memberRow{key: sxe(1, 2), id: "tvdb:2", season: 1, episode: 2}, false},
		{"another provider", core.MetadataTMDB, was, true},
		{"another episode", core.MetadataTVDB, memberRow{key: was.key, id: "tvdb:9", season: 1, episode: 1}, true},
		{"another number", core.MetadataTVDB, memberRow{key: was.key, id: was.id, season: 1, episode: 4}, true},
		{"another season", core.MetadataTVDB, memberRow{key: was.key, id: was.id, season: 2, episode: 1}, true},
	} {
		p := showPlan{by: tc.by, rows: []memberRow{tc.now}}
		if got := p.renumbers(showRow{by: core.MetadataTVDB}, map[core.RatingKey]memberRow{was.key: was}); got != tc.want {
			t.Errorf("%s: %t", tc.name, got)
		}
	}
}
