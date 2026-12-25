package keep

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// began says what jobs of a title are at work, as "auto retry, uhd add", and that those
// which began after id are of one batch.
func began(t *testing.T, s *Store, key core.RatingKey, id int64) string {
	t.Helper()
	var out []string
	batch := ""
	for _, version := range []string{AutoSlot, "small", "uhd"} {
		k, err := s.Find(t.Context(), key, scopeOf(key), version)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		check(t, err)
		for _, j := range activeJobs(t, s, k) {
			if j.ID <= id {
				continue
			}
			if out = append(out, version+" "+string(j.Kind)); batch == "" {
				batch = j.Batch
			}
			if j.Batch != batch || batch == "" {
				t.Errorf("%s has the batch %q beside %q", version, j.Batch, batch)
			}
		}
	}
	return strings.Join(out, ", ")
}

// Search on a title in several versions is for each of them that misses a copy. What one
// of them refuses is the answer only if nothing begins for another.
func TestSearchOfVersions(t *testing.T) {
	copyOf := func(versions ...string) func(*readyWorld, core.RatingKey, Hold) {
		return func(w *readyWorld, film core.RatingKey, h Hold) {
			for _, v := range versions {
				w.bind(versionRow(w.t, w.s, film, v), h, true)
			}
		}
	}
	job := func(version, set string) func(*readyWorld, core.RatingKey, Hold) {
		return func(w *readyWorld, film core.RatingKey, _ Hold) {
			w.exec(`UPDATE keep_jobs SET `+set+` WHERE keep_id=? AND status<>'done'`, versionRow(w.t, w.s, film, version).ID)
		}
	}
	for _, tc := range []struct {
		name string
		do   []func(*readyWorld, core.RatingKey, Hold)
		want string
		err  error
	}{
		{"none has one", nil, "auto retry, small retry, uhd retry", nil},
		{"one has one", []func(*readyWorld, core.RatingKey, Hold){copyOf("uhd")}, "auto retry, small retry", nil},
		{"all have one", []func(*readyWorld, core.RatingKey, Hold){copyOf(AutoSlot, "small", "uhd")}, "auto upgrade", nil},
		{"one is at work", []func(*readyWorld, core.RatingKey, Hold){job(AutoSlot, `status='running',owner_node='a'`)}, "small retry, uhd retry", nil},
		{"the only one without is at work", []func(*readyWorld, core.RatingKey, Hold){copyOf(AutoSlot, "small"), job("uhd", `status='running',owner_node='a'`)}, "", ErrBusy},
		{"one has no profile any more", []func(*readyWorld, core.RatingKey, Hold){func(w *readyWorld, film core.RatingKey, _ Hold) {
			w.exec(`UPDATE keep_titles SET profile='gone' WHERE id=?`, versionRow(w.t, w.s, film, AutoSlot).ID)
		}}, "small retry, uhd retry", nil},
		{"nobody has a profile any more", []func(*readyWorld, core.RatingKey, Hold){func(w *readyWorld, _ core.RatingKey, _ Hold) {
			w.exec(`UPDATE keep_titles SET profile='gone'`)
		}}, "", ErrProfileGone},
		{"the first is switched off", []func(*readyWorld, core.RatingKey, Hold){func(w *readyWorld, film core.RatingKey, _ Hold) {
			keptIn(w.t, w.s, film, []Version{{"uhd", "4K"}, {"small", "SD"}})
			fails(w.t, w.s, versionRow(w.t, w.s, film, "small"))
		}}, "small retry, uhd retry", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := newListWorld(t)
			_, h := w.readyFilm(9, "p", "a")
			film := must(w.s.add(t.Context(), Keep{TitleKey: core.MovieKey(1), Profile: "HD", Versions: threeOf}, owner, "press")).TitleKey
			w.exec(`UPDATE keep_jobs SET status='waiting',outcome='no-release',wait_until=?,due_at=?`, ms(w.clock.db.Add(time.Hour)), ms(w.clock.db.Add(time.Hour)))
			for _, do := range tc.do {
				do(w, film, h)
			}
			last := must(w.s.readIDs(t.Context(), `SELECT COALESCE(MAX(id),0) FROM keep_jobs`))[0]
			svc := w.upgrades()
			svc.KnownProfile = func(name string) bool { return name != "gone" }
			_, err := svc.Act(t.Context(), keeper, film, ActionSearch)
			if got := began(t, w.s, film, last); got != tc.want || !errors.Is(err, tc.err) {
				t.Errorf("began %q, %v; want %q, %v", got, err, tc.want, tc.err)
			}
		})
	}
}

// Whichever way a version comes, it is looked for as the first one of a title is: when the
// title is kept, when a person gives it one more, and when it stands again.
func TestVersionsAreLookedFor(t *testing.T) {
	w, _ := newListWorld(t)
	ctx, film := t.Context(), core.MovieKey(1)
	last := func() int64 { return must(w.s.readIDs(ctx, `SELECT COALESCE(MAX(id),0) FROM keep_jobs`))[0] }
	must(w.s.add(ctx, Keep{TitleKey: film, Profile: "HD", Versions: []Version{{AutoSlot, "HD"}, {"uhd", "4K"}}}, owner, "press"))
	if got := began(t, w.s, film, 0); got != "auto add, uhd add" {
		t.Errorf("kept: %s", got)
	}
	at := last()
	keptIn(t, w.s, film, threeOf)
	if got := began(t, w.s, film, at); got != "small add" {
		t.Errorf("one more: %s", got)
	}
	keptIn(t, w.s, film, []Version{{AutoSlot, "HD"}})
	if got := began(t, w.s, film, 0); got != "auto add" {
		t.Errorf("all others off: %s", got)
	}
	at = last()
	keptIn(t, w.s, film, threeOf)
	if got := began(t, w.s, film, at); got != "small add, uhd add" {
		t.Errorf("on again: %s", got)
	}
	// Nobody wants the title, and then somebody does.
	must(w.s.RemoveReason(ctx, versionRow(t, w.s, film, AutoSlot).ID, owner))
	at = last()
	must(w.s.add(ctx, Keep{TitleKey: film, Profile: "HD"}, owner, "press"))
	if got := began(t, w.s, film, at); !strings.HasPrefix(got, "auto add") {
		t.Errorf("kept again: %s", got)
	}
}

// A title whose number is another episode's now is searched for anew in all versions, once
// none of them is at work for the one before.
func TestSearchAnewOfVersions(t *testing.T) {
	w := newTellWorld(t)
	ctx := t.Context()
	service, _ := w.service()
	w.season(1, 2, 10)
	must(w.s.add(ctx, Keep{TitleKey: ep(1), Profile: "HD", Versions: threeOf}, owner, "press"))
	w.exec(`UPDATE keep_bindings SET story='tmdb:10'`)
	w.exec(`UPDATE keep_jobs SET status='waiting',outcome='no-release'`)
	w.half = true
	w.season(1, 2, 99)
	w.check()
	w.later(SecondLook)
	w.check()
	uhd := versionRow(t, w.s, ep(1), "uhd").ID
	w.exec(`UPDATE keep_jobs SET status='running',owner_node='a' WHERE keep_id=?`, uhd)
	if _, err := service.Act(ctx, keeper, ep(1), ActionSearch); !errors.Is(err, ErrBusy) {
		t.Errorf("while one is at work: %v", err)
	}
	if n := w.count(`SELECT COUNT(*) FROM keep_bindings WHERE story='tmdb:10'`); n != 3 {
		t.Errorf("%d are of the episode before", n)
	}
	w.exec(`UPDATE keep_jobs SET status='waiting',owner_node='' WHERE keep_id=?`, uhd)
	last := must(w.s.readIDs(ctx, `SELECT COALESCE(MAX(id),0) FROM keep_jobs`))[0]
	must(service.Act(ctx, keeper, ep(1), ActionSearch))
	if got := began(t, w.s, ep(1), last); got != "auto retry, small retry, uhd retry" {
		t.Errorf("began %s", got)
	}
	if n := w.count(`SELECT COUNT(*) FROM keep_bindings WHERE story='tmdb:99'`); n != 3 {
		t.Errorf("%d are of the episode now", n)
	}
}

// It is searched for in all versions also if each of them has a copy, which is of the
// episode before, and a pick for one of them waits as long as another is at work.
func TestSearchAnewOfVersionsWithCopies(t *testing.T) {
	w := newTellWorld(t)
	ctx := t.Context()
	service, _ := w.service()
	w.ready(ep(1), 9, tale(10, 2, 1))
	keptIn(t, w.s, ep(1), threeOf)
	hold := must(w.s.readIDs(ctx, `SELECT hold_id FROM keep_bindings WHERE hold_id IS NOT NULL`))[0]
	w.exec(`UPDATE keep_bindings SET hold_id=?,story='tmdb:10'`, hold)
	w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL`)
	w.half = true
	w.season(1, 2, 99)
	w.check()
	w.later(SecondLook)
	w.check()
	last := must(w.s.readIDs(ctx, `SELECT COALESCE(MAX(id),0) FROM keep_jobs`))[0]
	must(service.Act(ctx, keeper, ep(1), ActionSearch))
	if got := began(t, w.s, ep(1), last); got != "auto retry, small retry, uhd retry" {
		t.Errorf("began %s", got)
	}
}

// A pick gives such a title up in all versions too, so it waits until none is at work.
func TestPickAnewOfVersions(t *testing.T) {
	w := newTellWorld(t)
	ctx := t.Context()
	service, _ := w.service()
	w.season(1, 2, 10)
	k := must(w.s.add(ctx, Keep{TitleKey: ep(1), Profile: "HD", Versions: threeOf}, owner, "press"))
	w.exec(`UPDATE keep_bindings SET story='tmdb:10'`)
	w.exec(`UPDATE keep_jobs SET status='waiting',outcome='no-release'`)
	w.half = true
	w.season(1, 2, 99)
	w.check()
	w.later(SecondLook)
	w.check()
	k = must(w.s.Get(ctx, k.ID))
	w.exec(`INSERT INTO keep_candidates(keep_id,title_key,keep_revision,binding_revision,profile,checked_at,candidates,choices) SELECT ?,?,?,binding_revision,?,?,?,? FROM keep_jobs WHERE keep_id=?`,
		k.ID, int64(ep(1)), k.Revision, k.Profile, ms(w.clock.db), `{"episode":"tmdb:99","eligible":[{"name":"Signal"}],"ruledOut":[]}`,
		`[{"token":"t","row":0,"choice":{"v":1,"source":"s","release":"r","content":"`+hashA+`"}}]`, k.ID)
	uhd := versionRow(t, w.s, ep(1), "uhd").ID
	w.exec(`UPDATE keep_jobs SET status='running',owner_node='a' WHERE keep_id=?`, uhd)
	if _, err := service.Pick(ctx, keeper, ep(1), "t"); !errors.Is(err, ErrBusy) {
		t.Errorf("while one is at work: %v", err)
	}
	w.exec(`UPDATE keep_jobs SET status='waiting',owner_node='' WHERE keep_id=?`, uhd)
	must(service.Pick(ctx, keeper, ep(1), "t"))
	if n := w.count(`SELECT COUNT(*) FROM keep_bindings WHERE story='tmdb:99'`); n != 3 {
		t.Errorf("%d are of the episode now", n)
	}
}
