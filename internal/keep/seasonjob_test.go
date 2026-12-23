package keep

import (
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"
)

var offered = Pick{Version: 1, Source: "ix", Release: "pack", Content: hashA, Name: "Show.S01.1080p", Size: 9}

// season gives the first episode a season's job.
func (w *showWorld) season(j Job) Job {
	w.t.Helper()
	j.KeepID, j.Kind, j.ResumeRelease = w.find(sxe(1, 1)).ID, JobSeason, offered.Encode()
	if j.Status == JobRunning {
		j.OwnerNode, j.LeaseUntil = "a", w.clock.db.Add(90*time.Second)
	}
	return must(w.s.AddJob(w.t.Context(), j))
}

func (w *showWorld) person() {
	w.t.Helper()
	w.exec(`INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES(?,?,?,0)`, w.find(sxe(1, 1)).ID, owner.Reason, owner.Source)
}

func (w *showWorld) change(e ShowEdit) {
	w.t.Helper()
	must(Service{Store: w.s}.EditShow(w.t.Context(), keeper, w.show.ID, w.read().revision, e))
}

// A season's job goes on only while the show gets its episodes by itself, at
// every place that asks whether anything may be done. A person who keeps the
// episode too makes no difference.
func TestSeasonJobPermission(t *testing.T) {
	off, other := false, "4K"
	stop := func(w *showWorld) {
		must(Service{Store: w.s}.UnkeepShow(w.t.Context(), keeper, w.show.TitleKey))
	}
	for _, cause := range []struct {
		name    string
		change  func(*showWorld)
		allowed bool
	}{
		{"wanted", func(*showWorld) {}, true},
		{"wanted, and a person's", (*showWorld).person, true},
		{"does nothing by itself", func(w *showWorld) { w.change(ShowEdit{Auto: &off}) }, false},
		{"does nothing by itself, and a person's", func(w *showWorld) { w.person(); w.change(ShowEdit{Auto: &off}) }, false},
		{"another profile", func(w *showWorld) { w.change(ShowEdit{Profile: &other}) }, false},
		{"stopped", stop, false},
		{"stopped, and a person's", func(w *showWorld) { w.person(); stop(w) }, false},
		{"its season taken out", func(w *showWorld) { w.change(ShowEdit{Policy: &Policy{Seasons: []int{2}}}) }, false},
		{"its season taken out, and a person's", func(w *showWorld) { w.person(); w.change(ShowEdit{Policy: &Policy{Seasons: []int{2}}}) }, false},
		{"only a person's", func(w *showWorld) {
			w.person()
			w.exec(`DELETE FROM keep_reasons WHERE reason='monitor'`)
		}, false},
	} {
		for _, door := range []struct {
			name   string
			before func(*showWorld) func() error
		}{
			{"claim", func(w *showWorld) func() error {
				j := w.season(Job{})
				return func() error {
					_, err := w.s.Advance(w.t.Context(), j, "a", 0, func(_ *Store, j Job, now time.Time, valid bool) (Job, error) {
						if !valid {
							return j, ErrStale
						}
						j.Status, j.OwnerNode, j.LeaseUntil = JobRunning, "a", now.Add(time.Minute)
						return j, nil
					})
					return err
				}
			}},
			{"at work", func(w *showWorld) func() error {
				j := w.season(Job{Status: JobRunning})
				return func() error { return w.s.CheckLease(w.t.Context(), j) }
			}},
			{"add", func(w *showWorld) func() error {
				j := w.season(Job{Status: JobRunning})
				return func() error { _, err := w.s.BeginDispatch(w.t.Context(), dispatchFor(j, "acct", hashA)); return err }
			}},
			{"file selection", func(w *showWorld) func() error {
				d := must(w.s.BeginDispatch(w.t.Context(), dispatchFor(w.season(Job{Status: JobRunning}), "acct", hashA)))
				return func() error { _, err := w.s.BindSelection(w.t.Context(), d.ID, "T1", []string{"1"}); return err }
			}},
			{"copy of its own add", func(w *showWorld) func() error {
				j := w.season(Job{Status: JobRunning})
				d := must(w.s.BeginDispatch(w.t.Context(), dispatchFor(j, "acct", hashA)))
				return func() error {
					out, err := w.s.SettleDispatch(w.t.Context(), inline(j), Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptReady, ItemID: "T1"}, Publication: pubFor(d, "T1")}, park)
					if err == nil && !out.Bound {
						err = ErrStale
					}
					return err
				}
			}},
			{"a copy found", func(w *showWorld) func() error {
				j := w.season(Job{Status: JobRunning})
				return func() error {
					return w.s.Publish(w.t.Context(), j, Hold{Protocol: "torrent", ContentKey: hashB}, Route{ProviderID: "rd-1", AccountFP: "acct", ItemID: "T1", Origin: OriginMatched, Status: RoutePresent}, Binding{BoundBy: BoundByMatch, FilePath: "f"})
				}
			}},
		} {
			t.Run(cause.name+", "+door.name, func(t *testing.T) {
				w := newShowWorld(t, Policy{All: true}, 1, 1)
				w.pass(20)
				try := door.before(w)
				cause.change(w)
				if err := try(); cause.allowed && err != nil || !cause.allowed && !errors.Is(err, ErrStale) {
					t.Fatalf("%v, allowed %t", err, cause.allowed)
				}
			})
		}
	}
}

// A press makes the season's job the person's own, with an open add of it; a
// Search and a pick replace it in any state, but wait for an open add. The last
// person's leaving ends none.
func TestSeasonJobTakenOver(t *testing.T) {
	hour := testEpoch.Add(time.Hour)
	for _, tc := range []struct {
		name   string
		job    Job
		open   bool
		queued bool // after the press it starts at once
	}{
		{"queued", Job{}, false, true},
		{"running", Job{Status: JobRunning}, false, true},
		{"waiting", Job{Status: JobParked, Outcome: JobWaiting, Reason: ReasonAccountUnreadable, WaitUntil: hour, WaitProviderID: "rd-1", WaitAccountFP: "acct", FlagAt: hour}, false, true},
		{"running, its add sent", Job{Status: JobRunning}, true, true},
		{"downloading", Job{Status: JobRunning}, true, false},
	} {
		start := func(t *testing.T) (*showWorld, Job) {
			w := newShowWorld(t, Policy{All: true}, 1)
			must(w.db.ExecContext(t.Context(), `CREATE TABLE IF NOT EXISTS resolver_pins(rating_key BIGINT PRIMARY KEY, release_id TEXT NOT NULL, release_json TEXT NOT NULL,
 pinned_at BIGINT NOT NULL, last_status TEXT NOT NULL DEFAULT '', fallback INTEGER NOT NULL DEFAULT 0)`))
			w.pass(20)
			j := w.season(tc.job)
			if tc.open {
				d := must(w.s.BeginDispatch(t.Context(), dispatchFor(j, "acct", hashA)))
				if tc.name == "downloading" {
					j.Status, j.Outcome, j.WaitUntil = JobParked, JobDownloading, hour
					j = must(w.s.UpdateJob(t.Context(), j))
					w.exec(`UPDATE keep_dispatches SET state=?,item_id='T1',charged=1 WHERE dispatch_id=?`, DispatchPending, d.ID)
				}
			}
			if n := w.s.AddStatus().Presses; n != 0 {
				t.Fatalf("%d presses before one", n)
			}
			return w, must(w.s.Job(t.Context(), j.ID))
		}
		t.Run("press, "+tc.name, func(t *testing.T) {
			w, j := start(t)
			ctx := t.Context()
			must(wishes(w.s).Keep(ctx, actor(1, "sources.manage"), j.TitleKey))
			got := must(w.s.Job(ctx, j.ID))
			if got.Kind != JobAdd || got.Batch == j.Batch || got.ResumeRelease != "" || got.Revision == j.Revision || len(activeJobs(t, w.s, w.find(j.TitleKey))) != 1 {
				t.Fatalf("job %+v", got)
			}
			if tc.queued != (got.Status == JobQueued) || tc.queued && (got.OwnerNode != "" || !got.WaitUntil.IsZero()) || !tc.queued && (got.Status != j.Status || got.Outcome != j.Outcome || !got.WaitUntil.Equal(j.WaitUntil)) {
				t.Fatalf("job %+v", got)
			}
			if !tc.open && (got.Outcome != "" || got.Reason != "" || got.WaitAccountFP != "") {
				t.Fatalf("it still waits: %+v", got)
			}
			if n := w.s.AddStatus().Presses; n != 1 {
				t.Errorf("%d presses", n)
			}
			checkDue(t, w.db, tc.name)
			checkNeeds(t, w.s)
			if _, err := w.s.UpdateJob(ctx, j); !errors.Is(err, ErrStale) {
				t.Errorf("its worker goes on: %v", err)
			}
			// The show stops, the person stays: so does the job.
			w.stop()
			if ok := must(w.s.permitted(ctx, got)); !ok {
				t.Error("not permitted for the person")
			}
		})
		for _, door := range []string{"search", "pick"} {
			t.Run(door+", "+tc.name, func(t *testing.T) {
				w, j := start(t)
				ctx := t.Context()
				var err error
				if door == "search" {
					_, err = Service{Store: w.s}.Act(ctx, actor(2, "sources.manage"), j.TitleKey, ActionSearch)
				} else {
					err = Service{Store: w.s}.pickTx(ctx, j.TitleKey, false, func(st *Store, _ *sql.Tx, k Keep, cur *Job) error {
						_, err := st.supersede(ctx, *cur, Job{Kind: JobRetry, Batch: "pick", Reason: ReasonPicked, ResumeRelease: offered.Encode()})
						return err
					})
				}
				if tc.open {
					if !errors.Is(err, ErrBusy) {
						t.Fatal(err)
					}
					return
				}
				check(t, err)
				if got := must(w.s.Job(ctx, j.ID)); got.Status != JobCancelled {
					t.Errorf("job %+v", got)
				}
				if now := activeJobs(t, w.s, w.find(j.TitleKey)); len(now) != 1 || now[0].Kind != JobRetry {
					t.Errorf("jobs %+v", now)
				}
			})
		}
		t.Run("the last person leaves, "+tc.name, func(t *testing.T) {
			w, j := start(t)
			w.person()
			if row := must(w.s.Page(t.Context(), 0, 9, Evidence{})).Keeps; !slices.ContainsFunc(row, func(e Entry) bool { return e.ID == j.KeepID && e.Rows[0].Pick == nil }) {
				t.Errorf("shown as a pick: %+v", row)
			}
			must(w.s.RemoveReason(t.Context(), j.KeepID, owner))
			if got := must(w.s.Job(t.Context(), j.ID)); got.Status != j.Status || got.Revision != j.Revision {
				t.Errorf("job %+v", got)
			}
		})
	}
}

// What an ended job says of its release, and that none warns anybody, one
// closed by a server that does not know the kind neither.
func TestSeasonJobEnded(t *testing.T) {
	until := testEpoch.Add(5 * time.Hour)
	for _, tc := range []struct {
		name  string
		job   Job
		tried bool
		until time.Time
	}{
		{"queued", Job{}, false, time.Time{}},
		{"bound", Job{Status: JobDone}, false, time.Time{}},
		{"refused", Job{Status: JobFailed, Outcome: JobNoRelease, Attempts: []Attempt{{ReleaseID: "pack", Content: hashA, Outcome: "refused"}}}, true, time.Time{}},
		{"passed over", Job{Status: JobFailed, Outcome: JobNoRelease, Attempts: []Attempt{HeldNote("pack", hashA, until)}}, true, until},
		{"excluded nowhere, but its episode is not out", Job{Status: JobFailed, Outcome: JobNoRelease, Attempts: []Attempt{{ReleaseID: "pack", Content: hashA, Outcome: "not-held"}}}, false, time.Time{}},
		{"cancelled before anything was sent", Job{Status: JobCancelled}, false, time.Time{}},
		{"cancelled later", Job{Status: JobCancelled, Adds: 1, Attempts: []Attempt{{ReleaseID: "pack", Content: hashA, Outcome: "sent"}}}, true, time.Time{}},
		{"cancelled while the account was full", Job{Status: JobCancelled, Adds: 1, Attempts: []Attempt{{ReleaseID: "pack", Content: hashA, Outcome: "account-full"}}}, false, time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newShowWorld(t, Policy{All: true}, 1)
			w.pass(20)
			j := w.season(tc.job)
			if tried, at := TriedRelease(j); tried != tc.tried || !at.Equal(tc.until) {
				t.Errorf("tried %t until %s", tried, at)
			}
			if warned, _ := must3(w.s.Attention(t.Context())); warned {
				t.Error("it warns")
			}
			checkNeeds(t, w.s)
		})
	}
	t.Run("closed by an older server", func(t *testing.T) {
		w := newShowWorld(t, Policy{All: true}, 1)
		ctx := t.Context()
		w.pass(20)
		j := w.season(Job{})
		if closed := must(w.s.CloseInvalid(ctx, j.ID, j.Revision)); !closed {
			t.Fatal("not closed")
		}
		// It stores the warning by its own rule; the next leader corrects it.
		w.exec(`UPDATE keep_bindings SET job_need='exhausted' WHERE keep_id=?`, j.KeepID)
		for cursor, done := "", false; !done; {
			var err error
			cursor, done, err = w.s.CheckNeeds(ctx, cursor)
			check(t, err)
		}
		if warned, _ := must3(w.s.Attention(ctx)); warned {
			t.Error("it warns")
		}
		if tried, _ := TriedRelease(must(w.s.Job(ctx, j.ID))); tried {
			t.Error("a failure of the release")
		}
	})
	t.Run("without a release", func(t *testing.T) {
		w := newShowWorld(t, Policy{All: true}, 1)
		w.pass(20)
		for _, raw := range []string{"", "{}", Pick{Version: 1, Source: "ix", Release: "pack"}.Encode()} {
			if _, err := w.s.AddJob(t.Context(), Job{KeepID: w.find(sxe(1, 1)).ID, Kind: JobSeason, ResumeRelease: raw}); !errors.Is(err, ErrInvalidJob) {
				t.Errorf("%q: %v", raw, err)
			}
		}
	})
}
