package keep

import (
	"fmt"
	"testing"
	"time"
)

// When an add whose files were never selected ends, for every reason its
// selection stopped for, and for a job that only waits: nothing ends before
// StopLimit. From then on an add that cannot be selected, or whose reason no
// reading disproves, ends. Any other is handed back once, which its job has
// StopRepeat to act on. Only a refusing account, and a block with its end
// ahead, wait longer.
func TestUnselectedAddEnds(t *testing.T) {
	const parked, retrying = "parked for good", "tries again at a time"
	reasons := []string{"", parked, retrying}
	for r := range stopRules {
		if stopRules[r] != StopTimed { // no open add
			reasons = append(reasons, r)
		}
	}
	n := int64(8000)
	for _, reason := range reasons {
		for _, can := range []bool{true, false} {
			for _, created := range []bool{true, false} {
				for _, handed := range []bool{false, true} { // back to the job before the limit already
					n++
					t.Run(fmt.Sprintf("%s, can resume %v, created %v, handed back %v", reason, can, created, handed), func(t *testing.T) {
						s, db, clock := newTestStore(t)
						ctx := t.Context()
						j, d := openAdd(t, s, clock, n)
						d = must(s.BindSelection(ctx, d.ID, "T1", []string{"1"}))
						if reason == StopSelectionsSpent {
							d = must(s.BindSelection(ctx, d.ID, "T1", []string{"1"}))
						}
						sent := d.AuthorizedAt
						limit := sent.Add(StopLimit)
						j = asJob(t, s, j, JobParked, d.ReadAt)
						switch reason {
						case "":
						case parked:
							j.Park, j.WaitUntil = ParkPermanent, Passive
							j = must(s.UpdateJob(ctx, j))
						case retrying:
							j.WaitingSince, j.RetryAt = clock.db, limit.Add(20*time.Hour)
							j.WaitUntil = j.RetryAt
							j = must(s.UpdateJob(ctx, j))
						default:
							var until time.Time
							if reason == StopBlocked {
								until = sent.Add(7 * 24 * time.Hour)
							}
							due, _ := d.Stopped(reason, until, false, clock.db)
							j.StopSelection(reason, due)
							j = must(s.UpdateJob(ctx, j))
						}
						if handed {
							must(db.ExecContext(ctx, `UPDATE keep_dispatches SET state=? WHERE dispatch_id=?`, DispatchResumeReady, d.ID))
						}
						read := func(at time.Time, failed bool) (Dispatch, bool) {
							t.Helper()
							clock.db = at
							must(db.ExecContext(ctx, `UPDATE keep_dispatches SET read_at=? WHERE dispatch_id=?`, ms(at), d.ID)) // due
							in := Settlement{CanResume: can, DispatchID: d.ID, Reading: complete(at, ItemSelect, "T1"), Claim: strongClaim(d, "T1")}
							if !created {
								in.Claim = ownClaim(d, "T1")
							}
							if failed {
								in.Reading = Reading{State: ReadFailed, At: at}
							}
							must(s.SettleDispatch(ctx, leader, in, park))
							return openRow(t, db, d.ID)
						}
						over := func(at time.Time) {
							t.Helper()
							got := must(s.Job(ctx, j.ID))
							if !Spent(got.Attempts, d.ReleaseID, d.ContentKey) || got.Adds != 1 || got.SelectionStop != "" || got.Park != "" || got.WaitUntil.After(at) {
								t.Fatalf("the job does not go on: %+v", got)
							}
						}
						if _, open := read(limit.Add(-time.Minute), false); open == (reason == StopSelectionsSpent) {
							t.Fatalf("before the limit the add is open: %v", open)
						} else if !open {
							over(clock.db)
							return
						}
						if _, open := read(limit, true); !open {
							t.Fatal("a failed reading ended the add")
						}
						at := limit.Add(time.Minute)
						row, open := read(at, false)
						rule := stopRules[reason]
						if rule == StopOnAccount || reason == StopBlocked {
							at = sent.Add(6 * 24 * time.Hour)
							if _, open = read(at, false); !open || must(s.Job(ctx, j.ID)).SelectionStop != reason {
								t.Fatal("the add does not wait for the account or the block")
							}
							if rule == StopOnAccount {
								return
							}
							at = sent.Add(7 * 24 * time.Hour)
							row, open = read(at, false)
						}
						if rule == StopWaits || !can || !created {
							if open {
								t.Fatalf("still open: %+v", row)
							}
							over(at)
							return
						}
						got := must(s.Job(ctx, j.ID))
						if !open || row.State != DispatchResumeReady || !row.UpdatedAt.Equal(at) || got.SelectionStop != "" || got.Park != "" || got.WaitUntil.After(at) {
							t.Fatalf("not handed back: open %v, row %+v, job %+v", open, row, got)
						}
						// The job does not get to it, or parks again without a stop,
						// whatever is read meanwhile.
						if reason == parked {
							got.Park, got.WaitUntil = ParkPermanent, Passive
							must(s.UpdateJob(ctx, got))
						}
						for _, failed := range []bool{true, false} {
							if row, open = read(at.Add(StopRepeat-time.Minute), failed); !open || row.State != DispatchResumeReady || !row.UpdatedAt.Equal(at) {
								t.Fatalf("the turn is lost: open %v, row %+v", open, row)
							}
						}
						if row, open = read(at.Add(StopRepeat), false); open {
							t.Fatalf("still open: %+v", row)
						}
						over(clock.db)
					})
				}
			}
		}
	}
}

// What a stop of the job itself leads to. Once the selection was handed back
// after the limit, a stop without a time of its own ends the add, whatever
// the reason; the account's refusal does not. A turn from before the limit
// is not the last one.
func TestStopOfTheLastTurn(t *testing.T) {
	sent := testEpoch
	limit := sent.Add(StopLimit)
	for reason, rule := range stopRules {
		for _, handed := range []time.Duration{0, -time.Hour, time.Minute} { // back after the limit; 0 never
			for _, timed := range []bool{false, true} {
				d := Dispatch{State: DispatchSelecting, AuthorizedAt: sent, UpdatedAt: sent, SelectCount: 1}
				if handed != 0 {
					d.State, d.UpdatedAt = DispatchResumeReady, limit.Add(handed)
				}
				at := limit.Add(2 * time.Minute)
				var until time.Time
				if timed {
					until = at.Add(time.Hour)
				}
				due, failed := d.Stopped(reason, until, false, at)
				want := rule == StopEnds || !timed && (rule == StopRepeats || handed > 0 && rule != StopOnAccount)
				if failed != want || !failed && !due.Equal(until) {
					t.Errorf("%s, handed back %v, timed %v: due %v, failed %v, want %v", reason, handed, timed, due, failed, want)
				}
			}
		}
	}
}
