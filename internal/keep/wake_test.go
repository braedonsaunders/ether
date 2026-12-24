package keep

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// WakeAddsOff makes due now exactly the jobs parked because adds were off or
// an account cannot be read (automatic or picked), with a new revision and
// their outcome, reason and pick kept; every other job is untouched, and a
// second wake finds nothing. Of a pick only what it does not wait for is known:
// a file selection or a full account.
func TestWakeAddsOff(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	now := must(s.DatabaseTime(ctx))
	// A wake whose database clock fails reports it, with nothing parked
	// and (below) with parked jobs, which it leaves alone.
	boom := errors.New("clock")
	s.SetDatabaseClock(func(context.Context) (time.Time, error) { return time.Time{}, boom })
	if n, err := s.WakeAddsOff(ctx); !errors.Is(err, boom) || n != 0 {
		t.Fatalf("wake with a failing clock: %d, %v", n, err)
	}
	s.SetDatabaseClock(clock.database)
	show := must(s.Add(ctx, Keep{TitleKey: core.ShowKey(3), Scope: ScopeShow}, owner))
	n := 0
	add := func(j Job) Job {
		n++
		j.KeepID, j.TitleKey, j.Kind = show.ID, core.EpisodeKey(3, 1, n), JobAdd
		return must(s.AddJob(ctx, j))
	}
	later := now.Add(6 * time.Hour)
	rows := []struct {
		name string
		job  Job
		wake bool
	}{
		{"adds off", Job{Status: JobParked, Outcome: JobAddsOff, WaitUntil: later}, true},
		{"adds off, picked", Job{Status: JobParked, Outcome: JobAddsOff, Reason: ReasonPicked, ResumeRelease: "rel-1", WaitUntil: later}, true},
		{"adds off, backing off", Job{Status: JobParked, Outcome: JobAddsOff, WaitUntil: later, RetryAt: now.Add(time.Hour)}, true},
		{"no release", Job{Status: JobParked, Outcome: JobNoRelease, WaitUntil: later}, false},
		{"unreadable", Job{Status: JobParked, Outcome: JobWaiting, Reason: ReasonAccountUnreadable, WaitUntil: later}, true},
		{"unreadable, paused", Job{Status: JobParked, Outcome: JobWaiting, Reason: ReasonAccountUnreadable, WaitUntil: later, RetryAt: later}, true},
		{"picked, paused", Job{Status: JobParked, Outcome: JobWaiting, Reason: ReasonPicked, ResumeRelease: "rel-1", WaitUntil: later, RetryAt: later}, true},
		{"picked, file selection", Job{Status: JobParked, Outcome: JobWaiting, Reason: ReasonPicked, ResumeRelease: "rel-1", WaitUntil: later, SelectionStop: StopHeld}, false},
		{"picked, full account", Job{Status: JobParked, Outcome: JobWaiting, Reason: ReasonPicked, ResumeRelease: "rel-1", WaitUntil: later, WaitProviderID: "one", WaitAccountFP: "account"}, false},
		{"picked, downloading", Job{Status: JobParked, Outcome: JobDownloading, Reason: ReasonPicked, ResumeRelease: "rel-1", WaitUntil: later}, false},
		{"other wait, paused", Job{Status: JobParked, Outcome: JobWaiting, WaitUntil: later, RetryAt: later}, false},
		{"other wait", Job{Status: JobParked, Outcome: JobWaiting, WaitUntil: later}, false},
		{"awaiting add", Job{Status: JobParked, Reason: ReasonAwaitingAdd, WaitUntil: later}, false},
		{"permanent", Job{Status: JobParked, WaitUntil: Passive, Park: ParkPermanent, Reason: ReasonAccountUnreadable}, false},
		{"evidence", Job{Status: JobParked, WaitUntil: Passive, Park: ParkEvidence, Reason: ReasonPicked}, false},
		{"queued", Job{RetryAt: now.Add(time.Hour)}, false},
		{"running", Job{Status: JobRunning, OwnerNode: "a", LeaseUntil: clock.t.Add(time.Hour)}, false},
		{"done", Job{Status: JobDone, Outcome: JobAddsOff}, false},
	}
	jobs := make([]Job, len(rows))
	for i, r := range rows {
		jobs[i] = add(r.job)
	}
	woken := 0
	for _, r := range rows {
		if r.wake {
			woken++
		}
	}
	s.SetDatabaseClock(func(context.Context) (time.Time, error) { return time.Time{}, boom })
	if n, err := s.WakeAddsOff(ctx); !errors.Is(err, boom) || n != 0 {
		t.Fatalf("wake with a failing clock: %d, %v", n, err)
	}
	s.SetDatabaseClock(clock.database)
	if got := must(s.WakeAddsOff(ctx)); got != woken {
		t.Fatalf("woke %d, want %d", got, woken)
	}
	checkDue(t, db, "wake")
	for i, r := range rows {
		before, after := jobs[i], must(s.Job(ctx, jobs[i].ID))
		want := before
		if r.wake {
			want.WaitUntil, want.Revision, want.UpdatedAt = time.Time{}, before.Revision+1, after.UpdatedAt
			if want.Outcome != JobAddsOff {
				want.RetryAt = time.Time{} // the pause of an account as it was
			}
			if due, ok := dueAt(after).(int64); !ok || due != ms(want.RetryAt) {
				t.Errorf("%s: due %v, want its retry time %d", r.name, dueAt(after), ms(want.RetryAt))
			}
		}
		if !reflect.DeepEqual(after, want) {
			t.Errorf("%s:\n got %+v\nwant %+v", r.name, after, want)
		}
	}
	if got := must(s.WakeAddsOff(ctx)); got != 0 {
		t.Fatalf("a second wake woke %d", got)
	}
}
