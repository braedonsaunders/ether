package keep

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestNoRoom(t *testing.T) {
	at := func(h int) time.Time { return testEpoch.Add(time.Duration(h) * time.Hour) }
	for _, tc := range []struct {
		name   string
		takers []string
		full   map[string]time.Time
		want   time.Time
	}{
		{"nobody takes adds", nil, map[string]time.Time{"a": at(1)}, time.Time{}},
		{"one has room", []string{"a", "b"}, map[string]time.Time{"a": at(1)}, time.Time{}},
		{"the last has room", []string{"a", "b"}, map[string]time.Time{"b": at(1)}, time.Time{}},
		{"all are full", []string{"a", "b"}, map[string]time.Time{"a": at(3), "b": at(1)}, at(1)},
		{"one that takes none is full too", []string{"a"}, map[string]time.Time{"a": at(3), "b": at(1)}, at(3)},
	} {
		if got := NoRoom(tc.takers, tc.full); !got.Equal(tc.want) {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

// What is known of a full account is written with the refusal, which is no add. It
// ends when a reading shows that a download of Keep's there is over, one that was
// seen under way. What was only looked for or waits for a selection makes no room,
// nor does what Keep says of the files, nor one on another account. A torrent that
// rests because it was to be put back there rests no more, although a title is woken.
func TestFullAccountHasRoom(t *testing.T) {
	const other = "0000000000000000000000000000000000000abc"
	for _, tc := range []struct {
		name    string
		seen    bool // it was under way
		item    ItemState
		account string
		room    bool
	}{
		{"failed", true, ItemFailed, "a", true},
		{"gone", true, ItemAbsent, "a", true},
		{"its files are of no use", true, ItemUnusable, "a", false},
		{"goes on", true, ItemTransfer, "a", false},
		{"never seen under way", false, ItemFailed, "a", false},
		{"on another account", true, ItemFailed, "b", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newStallWorld(t)
			ctx := t.Context()
			_, d := w.follow(tc.account, other, "T1", "")
			if tc.account == "b" {
				must(w.db.ExecContext(ctx, `UPDATE keep_dispatches SET credential_fp='b cred' WHERE dispatch_id=?`, d.ID))
			}
			w.pass(time.Hour)
			if tc.seen {
				w.read(d, ItemTransfer, "T1", "", Motion{State: MotionTransferring})
			}
			j, refused, err := w.begin("a", hashA)
			check(t, err)
			full := func() time.Time {
				return must(w.s.FullAccounts(ctx, []string{refused.CredentialFP}, w.clock.db))[refused.CredentialFP]
			}
			until := w.clock.db.Add(HeldFor)
			out := must(w.s.SettleDispatch(ctx, inline(must(w.s.Job(ctx, j.ID))), Settlement{DispatchID: refused.ID, FullUntil: until,
				Receipt: Receipt{Outcome: ReceiptRejected, ClaimID: refused.ClaimID}}, park))
			if got := must(w.s.Job(ctx, j.ID)); !out.Full || out.Charged || !full().Equal(until) || got.Adds != 0 || len(got.Attempts) != 0 {
				t.Fatalf("refused: %+v, full until %s, %+v", out, full(), got)
			}
			must(w.db.ExecContext(ctx, `UPDATE keep_jobs SET status='waiting',outcome='waiting',wait_account_fp='a',wait_until=?,due_at=? WHERE id=?`, ms(until), ms(until), j.ID))
			must(w.db.ExecContext(ctx, `INSERT INTO keep_repairs(content_key,account_fp,started,until,outcome) VALUES('lost','a',0,?,'account-wait')`, ms(until)))
			w.pass(time.Hour)
			id := "T1"
			if tc.item == ItemAbsent {
				id = ""
			}
			w.read(d, tc.item, id, "", Motion{State: MotionTransferring})
			if room := full().IsZero(); room != tc.room {
				t.Errorf("full until %s", full())
			}
			if rests, woken := must(w.s.repairRecord(ctx, "lost", "a")).until, must(w.s.Job(ctx, j.ID)).WaitUntil.IsZero(); rests.IsZero() != tc.room || woken != tc.room {
				t.Errorf("the lost torrent rests until %s, a title is woken: %t", rests, woken)
			}
		})
	}
}

// What is over goes with the next refusal, so the table does not grow.
func TestFullAccountsThatAreOver(t *testing.T) {
	s, db, clock := newTestStore(t)
	for i := range 3 {
		check(t, s.noteFull(t.Context(), fmt.Sprint("cred", i), clock.db.Add(HeldFor), clock.db))
		clock.db = clock.db.Add(HeldFor)
	}
	var n int
	if check(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_account_full`).Scan(&n)); n != 1 {
		t.Errorf("%d rows", n)
	}
}

// One title is told of room: people's before those of lists, one before a season,
// then the one that has waited longest. The lost copies of the account are told with
// the first already. An edit tells all.
func TestWhoIsToldOfRoom(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	var jobs []Job
	for i, tc := range []struct {
		kind   JobKind
		waited time.Duration
		fp     string
		rank   int
	}{{JobSeason, 9 * time.Hour, "a", 0}, {JobAdd, time.Hour, "a", 0}, {JobRetry, 5 * time.Hour, "a", 0}, {JobAdd, 8 * time.Hour, "", 0}, {JobAdd, 20 * time.Hour, "a", 1}} {
		k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(int64(i + 1))}, owner))
		j := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
		must(db.ExecContext(ctx, `UPDATE keep_jobs SET kind=?,status='waiting',outcome='waiting',wait_account_fp=?,waiting_since=?,wait_until=?,due_at=?,rank=? WHERE id=?`,
			tc.kind, tc.fp, ms(clock.db.Add(-tc.waited)), ms(clock.db.Add(HeldFor)), ms(clock.db.Add(HeldFor)), tc.rank, j.ID))
		jobs = append(jobs, j)
	}
	for keep, account := range map[int]string{101: "a", 102: "b"} {
		must(db.ExecContext(ctx, `INSERT INTO keep_losses(keep_id,hold_id,account_fp,cause,at,due,why) VALUES(?,1,?,'gone',1,?,'account-wait')`, keep, account, ms(clock.db.Add(HeldFor))))
	}
	due := func() (out []int64) {
		t.Helper()
		check(t, s.each(ctx, `SELECT id FROM keep_jobs WHERE due_at<=? ORDER BY id`, func(rows *sql.Rows) error {
			var id int64
			err := rows.Scan(&id)
			out = append(out, id)
			return err
		}, ms(clock.db)))
		return out
	}
	for _, want := range [][]int64{{jobs[2].ID}, {jobs[1].ID, jobs[2].ID}, {jobs[0].ID, jobs[1].ID, jobs[2].ID}} { // one that is due already is not told again
		if s.wakeForRoom(ctx, "a"); !slices.Equal(due(), want) {
			t.Errorf("told %v of %v", due(), jobs)
		}
		if lost := must(s.readIDs(ctx, `SELECT keep_id FROM keep_losses WHERE due=0`)); !slices.Equal(lost, []int64{101}) {
			t.Errorf("told the lost copies of %v", lost)
		}
	}
	if n := must(s.AccountsEdited(ctx)); n != 4 || !slices.Equal(due(), []int64{jobs[0].ID, jobs[1].ID, jobs[2].ID, jobs[4].ID}) {
		t.Errorf("an edit told %d: %v", n, due())
	}
}

// A job's adds only grow, but where it begins to wait for room with all of them
// used.
func TestCountAnew(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	for _, adds := range []int{3, MaxAdds} {
		j := runningJob(t, s, clock, int64(adds))
		j.Adds = adds
		j = must(s.UpdateJob(ctx, j))
		less := j
		less.Adds--
		if _, err := s.UpdateJob(ctx, less); !errors.Is(err, ErrStale) {
			t.Errorf("%d: a smaller number: %v", adds, err)
		}
		j.CountAnew()
		want := adds
		if adds == MaxAdds {
			want = 0
		}
		if j = must(s.UpdateJob(ctx, j)); j.Adds != want {
			t.Errorf("%d: %d", adds, j.Adds)
		}
		if j.Adds == 0 {
			j.Adds = 2
			j = must(s.UpdateJob(ctx, j))
			if j.Adds--; !errors.Is(dropped(s.UpdateJob(ctx, j)), ErrStale) {
				t.Error("it may shrink from then on")
			}
		}
	}
}

// Its history does not keep the count from beginning anew because of what searches
// saw, but only once it has that many noes of accounts.
func TestCountAnewWithLongHistory(t *testing.T) {
	for _, account := range []string{"", "a"} {
		j := Job{Adds: MaxAdds}
		for i := range attemptNotes {
			j.Attempts = append(j.Attempts, Attempt{ReleaseID: fmt.Sprint(i), Outcome: "not-held", Account: account})
		}
		if j.CountAnew(); (j.Adds == 0) != (account == "") {
			t.Errorf("account %q: %d", account, j.Adds)
		}
	}
	// An add that was used up for good goes on counting.
	for _, spent := range []int{4, MaxAdds} {
		j := Job{Adds: MaxAdds}
		for i := range spent {
			j.Attempts = append(j.Attempts, Attempt{ReleaseID: fmt.Sprint(i), Outcome: "refused", Spends: true})
		}
		if j.CountAnew(); j.Adds != spent {
			t.Errorf("%d spent: %d", spent, j.Adds)
		}
	}
}

func dropped(_ Job, err error) error { return err }

// What an account said no to: how long it counts, and that it ends nothing sooner
// that stands there, nor what is known of a stall.
func TestExclusionByWhatWasSaid(t *testing.T) {
	w := newStallWorld(t)
	ctx := t.Context()
	know := func() Exclusion {
		return must(w.s.Exclusions(ctx, Job{}, []string{"a"}, []string{hashA}, w.clock.db))[OpenContent{ContentKey: hashA, AccountFP: "a"}]
	}
	for _, tc := range []struct {
		why  string
		want time.Duration
	}{{NoUncached, HeldFor}, {NoDeclined, HeldFor}, {NoBlocked, ExcludedFor}, {NoUncached, ExcludedFor}} {
		check(t, w.s.exclude(ctx, "a", hashA, tc.why, w.clock.db))
		if x := know(); !x.Until.Equal(w.clock.db.Add(tc.want)) {
			t.Errorf("%s: until %s", tc.why, x.Until)
		}
	}
	if x := know(); x.Reason != NoBlocked {
		t.Errorf("%+v", x)
	}
	check(t, w.s.exclude(ctx, "a", hashA, attemptStalled, w.clock.db))
	w.pass(ExcludedFor)
	check(t, w.s.exclude(ctx, "a", hashA, NoUncached, w.clock.db))
	if x := know(); x.Over || x.Reason != attemptStalled {
		t.Errorf("after a stall: %+v", x)
	}
	if w.pass(HeldFor); !know().Over {
		t.Errorf("then: %+v", know())
	}
	for _, cachedOnly := range []bool{true, false} {
		must(w.db.ExecContext(ctx, `UPDATE keep_exclusions SET reason='not-cached',until=?`, ms(w.clock.db.Add(time.Hour))))
		err := w.s.excluded(ctx, Job{}, Dispatch{AccountFP: "a", ContentKey: hashA, CachedOnly: cachedOnly}, w.clock.db)
		if (err != nil) != cachedOnly {
			t.Errorf("cached only %t: %v", cachedOnly, err)
		}
	}
}
