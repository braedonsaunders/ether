package keep

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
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
		of   string // the version that is pressed, "" for the title
	}{
		{"none has one", nil, "auto retry, small retry, uhd retry", nil, ""},
		{"one has one", []func(*readyWorld, core.RatingKey, Hold){copyOf("uhd")}, "auto retry, small retry", nil, ""},
		{"all have one", []func(*readyWorld, core.RatingKey, Hold){copyOf(AutoSlot, "small", "uhd")}, "auto upgrade", nil, ""},
		{"one is at work", []func(*readyWorld, core.RatingKey, Hold){job(AutoSlot, `status='running',owner_node='a'`)}, "small retry, uhd retry", nil, ""},
		{"the only one without is at work", []func(*readyWorld, core.RatingKey, Hold){copyOf(AutoSlot, "small"), job("uhd", `status='running',owner_node='a'`)}, "", ErrBusy, ""},
		{"one has no profile any more", []func(*readyWorld, core.RatingKey, Hold){func(w *readyWorld, film core.RatingKey, _ Hold) {
			w.exec(`UPDATE keep_titles SET profile='gone' WHERE id=?`, versionRow(w.t, w.s, film, AutoSlot).ID)
		}}, "small retry, uhd retry", nil, ""},
		{"nobody has a profile any more", []func(*readyWorld, core.RatingKey, Hold){func(w *readyWorld, _ core.RatingKey, _ Hold) {
			w.exec(`UPDATE keep_titles SET profile='gone'`)
		}}, "", ErrProfileGone, ""},
		{"the first is switched off", []func(*readyWorld, core.RatingKey, Hold){func(w *readyWorld, film core.RatingKey, _ Hold) {
			keptIn(w.t, w.s, film, []Version{{"uhd", "4K"}, {"small", "SD"}})
			fails(w.t, w.s, versionRow(w.t, w.s, film, "small"))
		}}, "small retry, uhd retry", nil, ""},

		{"one that misses it is pressed", nil, "uhd retry", nil, "uhd"},
		{"one that has it", []func(*readyWorld, core.RatingKey, Hold){copyOf("uhd")}, "uhd upgrade", nil, "uhd"},
		{"one that misses it, beside one that has it", []func(*readyWorld, core.RatingKey, Hold){copyOf(AutoSlot, "uhd")}, "small retry", nil, "small"},
		{"one that is at work", []func(*readyWorld, core.RatingKey, Hold){job("uhd", `status='running',owner_node='a'`)}, "", ErrBusy, "uhd"},
		{"one beside another that is at work", []func(*readyWorld, core.RatingKey, Hold){job("uhd", `status='running',owner_node='a'`)}, "auto retry", nil, AutoSlot},
		{"one that it is not kept in", nil, "", ErrNotFound, "other"},
		{"none stands", []func(*readyWorld, core.RatingKey, Hold){func(w *readyWorld, film core.RatingKey, _ Hold) {
			w.exec(`UPDATE keep_titles SET has_version=0 WHERE title_key=?`, int64(film))
		}}, "", ErrNotEligible, ""},
		{"none stands, one is pressed", []func(*readyWorld, core.RatingKey, Hold){func(w *readyWorld, film core.RatingKey, _ Hold) {
			w.exec(`UPDATE keep_titles SET has_version=0 WHERE title_key=?`, int64(film))
		}}, "", ErrNotFound, "uhd"},
		{"the first one, which is switched off", []func(*readyWorld, core.RatingKey, Hold){func(w *readyWorld, film core.RatingKey, _ Hold) {
			keptIn(w.t, w.s, film, []Version{{"uhd", "4K"}, {"small", "SD"}})
		}}, "", ErrNotFound, AutoSlot},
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
			_, err := svc.OfVersion(tc.of).Act(t.Context(), keeper, film, ActionSearch)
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

// A title whose number is another episode's now is searched for anew in all versions,
// whichever is pressed, once none of them is at work for the one before.
func TestSearchAnewOfVersions(t *testing.T) {
	for _, pressed := range []string{"", "uhd"} {
		t.Run("pressed "+pressed, func(t *testing.T) {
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
			if _, err := service.OfVersion(pressed).Act(ctx, keeper, ep(1), ActionSearch); !errors.Is(err, ErrBusy) {
				t.Errorf("while one is at work: %v", err)
			}
			w.exec(`UPDATE keep_jobs SET status='queued',owner_node='' WHERE keep_id=?`, uhd)
			if _, err := service.OfVersion(pressed).Act(ctx, keeper, ep(1), ActionSearch); !errors.Is(err, ErrBusy) {
				t.Errorf("while one is in line: %v", err)
			}
			if n := w.count(`SELECT COUNT(*) FROM keep_bindings WHERE story='tmdb:10'`); n != 3 {
				t.Errorf("%d are of the episode before", n)
			}
			w.exec(`UPDATE keep_jobs SET status='waiting',owner_node='' WHERE keep_id=?`, uhd)
			last := must(w.s.readIDs(ctx, `SELECT COALESCE(MAX(id),0) FROM keep_jobs`))[0]
			must(service.OfVersion(pressed).Act(ctx, keeper, ep(1), ActionSearch))
			if got := began(t, w.s, ep(1), last); got != "auto retry, small retry, uhd retry" {
				t.Errorf("began %s", got)
			}
			if n := w.count(`SELECT COUNT(*) FROM keep_bindings WHERE story='tmdb:99'`); n != 3 {
				t.Errorf("%d are of the episode now", n)
			}
		})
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

// A pick gives such a title up in all versions too, so it waits until none is at work. Those
// beside the picked one that have no copy are searched for: the mark had ended their work.
func TestPickAnewOfVersions(t *testing.T) {
	for _, own := range []bool{true, false} { // or what only a show keeps: its season looks for the others
		t.Run(fmt.Sprint("own ", own), func(t *testing.T) {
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
			w.exec(`UPDATE keep_jobs SET status='queued' WHERE keep_id=?`, uhd)
			if _, err := service.Pick(ctx, keeper, ep(1), "t"); !errors.Is(err, ErrBusy) {
				t.Errorf("while one is in line: %v", err)
			}
			w.exec(`UPDATE keep_jobs SET status='waiting' WHERE keep_id=?`, uhd)
			w.exec(`UPDATE keep_jobs SET status='cancelled',due_at=NULL WHERE keep_id=?`, versionRow(t, w.s, ep(1), "small").ID)
			last := must(w.s.readIDs(ctx, `SELECT MAX(id) FROM keep_jobs`))[0]
			if !own {
				w.exec(`UPDATE keep_reasons SET reason='monitor',source='77'`)
				check(t, w.s.personTx(ctx, func(tx *sql.Tx) error {
					st := w.s.WithTx(tx)
					return service.searchBeside(ctx, tx, st, must(st.lockVersionRows(ctx, k.ID)), k.ID, Story{}, "b")
				}))
				if got := began(t, w.s, ep(1), last); got != "" {
					t.Errorf("began %s", got)
				}
				return
			}
			must(service.Pick(ctx, keeper, ep(1), "t"))
			if n := w.count(`SELECT COUNT(*) FROM keep_bindings WHERE story='tmdb:99'`); n != 3 {
				t.Errorf("%d are of the episode now", n)
			}
			if got := began(t, w.s, ep(1), last); got != "auto retry, small retry, uhd retry" {
				t.Errorf("began %s", got)
			}
			if j := activeJobs(t, w.s, k); len(j) != 1 || j[0].Reason != ReasonPicked {
				t.Errorf("the picked one has %+v", j)
			}
		})
	}
}

// Whether a lost copy may come back as an NZB is asked of the profile of the version that
// lost it: here no account takes an add, so only that version has a job.
func TestNZBsForTheVersionThatMayTakeThem(t *testing.T) {
	w, hashes := lossWorld(t, 5)
	ctx := t.Context()
	first := must(w.s.Get(ctx, 1))
	hold := must(w.s.Bindings(ctx, 1))[0].HoldID
	keptIn(t, w.s, first.TitleKey, []Version{{AutoSlot, "4K"}, {"small", "SD"}})
	small := versionRow(t, w.s, first.TitleKey, "small")
	w.bind(small, must(w.s.Hold(ctx, hold)), true)
	w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL`)
	for range 2 {
		w.outageReading("1- 4+", hashes)
	}
	delete(w.creds, "p")
	w.creds[UsenetProvider], w.creds["q"] = "set", "other" // q takes no adds
	w.s.SetUsenetSources(func(profile string) bool { return profile == "SD" })
	w.repairs(noAdds)
	if got := must(w.s.readIDs(ctx, `SELECT keep_id FROM keep_jobs WHERE status='queued'`)); !slices.Equal(got, []int64{small.ID}) {
		t.Errorf("jobs of %v, want %d: %s", got, small.ID, losses(t, w.s))
	}
}

// A torrent that several versions of a title lost is put back once, for all of them. If
// something of its own holds up one version, a pick or a person's Search, another one has
// it put back. If the account refuses it, each version goes on with a search of its own
// round, in which one asks for all.
func TestLostTorrentOfVersions(t *testing.T) {
	for _, tc := range []struct {
		name  string
		set   func(w *readyWorld, first Keep)
		by    string // the version that has it put back
		ends  string
		after string // the losses that are open in the end, and whose own jobs are
	}{
		{"all three", nil, AutoSlot, "matched", ""},
		{"a pick of the first could not be had", func(w *readyWorld, first Keep) {
			p := Pick{Version: 1, Source: "s", Release: "r", Content: hashOf(77), Name: "Other"}
			must(w.s.AddJob(t.Context(), Job{KeepID: first.ID, Kind: JobRetry, Reason: ReasonPicked, ResumeRelease: p.Encode()}))
			w.ended(first.ID, JobFailed, "refused")
		}, "small", "matched", ""},
		{"a person searches for the first", func(w *readyWorld, first Keep) {
			must(w.s.AddJob(t.Context(), Job{KeepID: first.ID, Kind: JobRetry}))
		}, "small", "matched", ""},
		{"it is refused", nil, AutoSlot, "refused", "auto gone put-back queued, small gone put-back queued, uhd gone put-back queued"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, hashes := lossWorld(t, 5)
			ctx := t.Context()
			first := must(w.s.Get(ctx, 1))
			hold := must(w.s.Bindings(ctx, 1))[0].HoldID
			keptIn(t, w.s, first.TitleKey, []Version{{AutoSlot, "4K"}, {"small", "SD"}, {"uhd", "4K"}})
			for _, version := range []string{"small", "uhd"} {
				w.bind(versionRow(t, w.s, first.TitleKey, version), must(w.s.Hold(ctx, hold)), true)
			}
			w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL`)
			for range 2 {
				w.outageReading("1- 4+", hashes)
			}
			if tc.set != nil {
				tc.set(w, first)
			}
			by := versionRow(t, w.s, first.TitleKey, tc.by).ID
			if got := w.repairs(RepairEnv{}); !slices.Equal(got, []int64{by}) {
				t.Fatalf("began %v, want %d", got, by)
			}
			if tc.ends == "matched" {
				check(t, w.s.PutRoute(ctx, Route{HoldID: hold, ProviderID: "p", AccountFP: "a", ItemID: "new", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: w.clock.db}))
				w.ended(by, JobDone, "matched")
			} else {
				w.ended(by, JobFailed, tc.ends)
			}
			if got := w.repairs(RepairEnv{}); len(got) != 0 {
				t.Errorf("put back again for %v", got)
			}
			var open []string
			check(t, w.s.each(ctx, `SELECT k.slot,l.cause||' '||COALESCE((SELECT j.kind||' '||j.status FROM keep_jobs j WHERE j.keep_id=k.id AND j.status<>'failed' AND j.status<>'done'),'')
 FROM keep_losses l JOIN keep_titles k ON k.id=l.keep_id WHERE l.ended IS NULL ORDER BY k.slot`, func(rows *sql.Rows) error {
				var slot, cause string
				err := rows.Scan(&slot, &cause)
				open = append(open, slot+" "+cause)
				return err
			}))
			if got := strings.Join(open, ", "); got != tc.after {
				t.Errorf("lost in the end: %q, want %q", got, tc.after)
			}
		})
	}
}
