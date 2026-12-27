package keep

import (
	"cmp"
	"database/sql"
	"encoding/json"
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
	}{{JobSeason, 9 * time.Hour, "a", 0}, {JobAdd, time.Hour, "a", 0}, {JobRetry, 5 * time.Hour, "a", 0}, {JobAdd, 8 * time.Hour, "", 0}, {JobAdd, 20 * time.Hour, "a", 1}, {JobAdd, 30 * time.Hour, "", 0}} {
		k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(int64(i + 1))}, owner))
		j := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
		must(db.ExecContext(ctx, `UPDATE keep_jobs SET kind=?,status='waiting',outcome='waiting',wait_account_fp=?,waiting_since=?,wait_until=?,due_at=?,rank=? WHERE id=?`,
			tc.kind, tc.fp, ms(clock.db.Add(-tc.waited)), ms(clock.db.Add(HeldFor)), ms(clock.db.Add(HeldFor)), tc.rank, j.ID))
		jobs = append(jobs, j)
	}
	must(db.ExecContext(ctx, `UPDATE keep_jobs SET adds=? WHERE id=?`, MaxAdds, jobs[5].ID)) // it waits for accounts alone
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
	if n := must(s.AccountsEdited(ctx)); n != 5 || !slices.Equal(due(), []int64{jobs[0].ID, jobs[1].ID, jobs[2].ID, jobs[4].ID, jobs[5].ID}) {
		t.Errorf("an edit told %d: %v", n, due())
	}
}

// A job's adds only grow.
func TestAddsOnlyGrow(t *testing.T) {
	s, _, clock := newTestStore(t)
	j := runningJob(t, s, clock, 1)
	j.Adds = MaxAdds
	j = must(s.UpdateJob(t.Context(), j))
	if j.Adds--; !errors.Is(dropped(s.UpdateJob(t.Context(), j)), ErrStale) {
		t.Error("a smaller number")
	}
}

// What a job's history says of a release: that it is one of the ten, who is not asked
// for it again, and whether another account may take it.
func TestWhatWasSaidOfARelease(t *testing.T) {
	no := func(id, account, why string, until time.Time) Attempt {
		return Attempt{ReleaseID: id, Outcome: attemptFailed, Account: account, No: why, Counted: true, Until: ms(until)}
	}
	first, later := testEpoch.Add(HeldFor), testEpoch.Add(HeldFor+time.Hour)
	large, stalled, before := no("2", "a", NoTooLarge, later), no("3", "a", "", later), no("5", "a", NoDeclined, testEpoch)
	large.Size, stalled.Outcome, before.Counted = 50, attemptStalled, false
	j := Job{Attempts: []Attempt{no("1", "a", NoDeclined, later), no("1", "b", NoThere, first), large, stalled, {ReleaseID: "4", Outcome: "refused", Counted: true}, before, {ReleaseID: "7", Outcome: unconfirmedMiss, Counted: true, Account: "a"}}}
	for _, tc := range []struct {
		id      string
		size    int64
		account string
		counted bool
		no      bool
	}{
		{"1", 10, "a", false, true},
		{"1", 10, "b", false, false}, // it has the torrent: asked again once that is over
		{"1", 10, "c", true, false},
		{"2", 50, "a", false, true},
		{"2", 50, "b", true, false},
		{"3", 10, "a", false, false}, // it stood still there
		{"3", 10, "b", true, false},
		{"4", 10, "a", false, false}, // it is spent
		{"5", 10, "a", false, false}, // in an earlier job
		{"6", 49, "a", false, false},
		{"6", 50, "a", false, true},
		{"6", 60, "a", false, true},
		{"6", 60, "b", false, false},
		{"6", 0, "a", false, false},  // not known
		{"7", 10, "a", false, false}, // it never showed up: another send there is another add
		{"7", 10, "b", true, false},  // and one to another account is not
	} {
		if counted, no := j.Counted(tc.id, "", tc.account), j.SaidNo(tc.id, "", tc.size, tc.account); counted != tc.counted || no != tc.no {
			t.Errorf("%+v: counted %t, no %t", tc, counted, no)
		}
	}
	if at := j.There("1", "", "b"); !at.Equal(first) || !j.There("1", "", "a").IsZero() || !j.WaitsForOthers().Equal(later) || !j.Open() {
		t.Errorf("there until %s, waits until %s, open %t", at, j.WaitsForOthers(), j.Open())
	}
	if j.Attempts = j.Attempts[1:2]; !j.WaitsForOthers().Equal(first) {
		t.Errorf("none said no, and one has it: %s", j.WaitsForOthers())
	}
	if j.Attempts = []Attempt{{ReleaseID: "4", Outcome: "refused", Counted: true}, before}; j.Open() || !j.WaitsForOthers().IsZero() {
		t.Errorf("one that is spent waits for nobody: %+v", j)
	}
}

// Whatever became of an add, its account is known, and another one may have the release
// without a further place of the ten. Only one that did not get the torrent done is left
// out for a pick, and only of such a release a search's note is not taken any more.
func TestWhoHadARelease(t *testing.T) {
	for _, tc := range []struct {
		outcome string
		there   bool
	}{{attemptFailed, true}, {attemptStalled, true}, {unconfirmedMiss, false}, {unselectedMiss, false}} {
		s, _, _ := newTestStore(t)
		a := Attempt{ReleaseID: "r", Content: hashA, Outcome: tc.outcome, Account: "a", Counted: true}
		j := Job{Reason: ReasonPicked, Attempts: []Attempt{a}}
		if j.Counted("r", hashA, "a") || !j.Counted("r", hashA, "b") || !j.Open() || Spent(j.Attempts, "r", hashA) {
			t.Errorf("%s: counted for a %t, for b %t, open %t", tc.outcome, j.Counted("r", hashA, "a"), j.Counted("r", hashA, "b"), j.Open())
		}
		_, out := must(s.Exclusions(t.Context(), j, []string{"a", "b"}, []string{hashA}, testEpoch))[OpenContent{ContentKey: hashA, AccountFP: "a"}]
		if failed := failedOn(j.Attempts, "r", hashA, "a"); out != tc.there || failed != tc.there {
			t.Errorf("%s: left out for the pick %t, %t", tc.outcome, out, failed)
		}
		if said := NoteAttempts(j, []Attempt{{ReleaseID: "r", Content: hashA, Outcome: "not-held"}}, testEpoch).Attempts; (len(said) == 1) != tc.there {
			t.Errorf("%s: then %+v", tc.outcome, said)
		}
	}
	// Ten of them in vain, and no account said no: the last says until when others are
	// waited for. An older server wrote no time down.
	ten := Job{Adds: MaxAdds}
	for i := range MaxAdds {
		ten.Attempts = append(ten.Attempts, Attempt{ReleaseID: fmt.Sprint(i), Outcome: unselectedMiss, Account: "a", Counted: true, Until: ms(testEpoch.Add(time.Duration(i) * time.Hour))})
	}
	if at := ten.WaitsForOthers(); !at.Equal(testEpoch.Add((MaxAdds - 1) * time.Hour)) {
		t.Errorf("ten in vain wait until %s", at)
	}
	if ten.Adds--; !ten.WaitsForOthers().IsZero() {
		t.Error("nobody has answered, and there are adds left")
	}
	for i := range ten.Attempts {
		ten.Attempts[i].Until = 0
	}
	if ten.Adds++; ten.WaitsForOthers().IsZero() || ten.WaitsForOthers().After(testEpoch) {
		t.Errorf("without a time they wait until %s", ten.WaitsForOthers())
	}
	j := Job{Attempts: slices.Repeat([]Attempt{{ReleaseID: "r", Outcome: unconfirmedMiss, Account: "a", Counted: true}}, UnconfirmedMisses)}
	if j.Open() || j.Counted("r", "", "b") {
		t.Error("it is spent")
	}
}

// The size beside the name of one file is not that of a pack.
func TestSizeOfAFile(t *testing.T) {
	one := 1
	for _, tc := range []struct {
		name   string
		target *core.ReleaseTarget
		want   bool
	}{
		{"Signal.S01.1080p", &core.ReleaseTarget{Season: 1, Episode: 2, FileName: "Signal.S01E02.mkv"}, true},
		{"Signal.S01.1080p", &core.ReleaseTarget{Season: 1, Episode: 2, ExactFile: "Signal.S01E02.mkv"}, true},
		{"Signal.S01.1080p", &core.ReleaseTarget{Season: 1, Episode: 2, FileIndex: &one}, true},
		{"Signal.S01.1080p", &core.ReleaseTarget{Season: 1, Episode: 2}, false},
		{"Signal.S01E02.1080p", &core.ReleaseTarget{Season: 1, Episode: 2, FileName: "Signal.S01E02.mkv"}, false},
		{"Signal.S01.1080p", nil, false},
	} {
		d := Dispatch{ReleaseName: tc.name}
		if tc.target != nil {
			d.Target = string(must(json.Marshal(tc.target)))
		}
		if d.sizeOfFile() != tc.want {
			t.Errorf("%s, %+v", tc.name, tc.target)
		}
	}
}

// No add leaves to an account that said no in the same job, whoever asks for it, and one
// of a counted release leaves after the tenth.
func TestNoSecondQuestion(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason string
		had    []Attempt
		size   int64
		want   error
	}{
		{"a new release", "", nil, 100, ErrSendsSpent},
		{"another account said no", "", []Attempt{{Account: "b", No: NoDeclined}}, 100, nil},
		{"this one did", "", []Attempt{{Account: "acct", No: NoUncached}}, 100, &ExcludedError{}},
		{"to a pick", ReasonPicked, []Attempt{{Account: "acct", No: NoUncached}}, 100, &ExcludedError{}},
		{"it has the torrent", "", []Attempt{{Account: "acct", No: NoThere, Until: ms(testEpoch.Add(HeldFor))}}, 100, &ExcludedError{}},
		{"it had it, and no add is left", "", []Attempt{{Account: "acct", No: NoThere, Until: ms(testEpoch.Add(-HeldFor))}}, 100, ErrSendsSpent},
		{"it stood still there, and no add is left", "", []Attempt{{Account: "b", No: NoDeclined}, {Outcome: attemptStalled, Account: "acct"}}, 100, ErrSendsSpent},
		{"it failed there", "", []Attempt{{Account: "acct"}}, 100, &ExcludedError{}},
		{"too large for it", "", []Attempt{{Account: "b", No: NoDeclined}, {ReleaseID: "other", Content: hashB, Account: "acct", No: NoTooLarge, Size: 100}}, 100, &ExcludedError{}},
		{"smaller than what was", "", []Attempt{{Account: "b", No: NoDeclined}, {ReleaseID: "other", Content: hashB, Account: "acct", No: NoTooLarge, Size: 101}}, 100, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, clock := newTestStore(t)
			j := runningJob(t, s, clock, 1)
			d := dispatchFor(j, "acct", hashA)
			d.ReleaseSize = tc.size
			j.Adds, j.Reason = MaxAdds, tc.reason
			if _, no := tc.want.(*ExcludedError); no {
				j.Adds = 1 // that is not for want of an add
			}
			for _, a := range tc.had {
				if a.Outcome, a.Counted = cmp.Or(a.Outcome, attemptFailed), true; a.ReleaseID == "" {
					a.ReleaseID, a.Content = d.ReleaseID, d.ContentKey
				}
				if a.Account == "acct" {
					a.Account = d.AccountFP
				}
				j.Attempts = append(j.Attempts, a)
			}
			j = must(s.UpdateJob(t.Context(), j))
			_, err := s.BeginDispatch(t.Context(), d)
			var excluded *ExcludedError
			if _, no := tc.want.(*ExcludedError); no != errors.As(err, &excluded) || !no && !errors.Is(err, tc.want) {
				t.Errorf("%v, want %v", err, tc.want)
			}
		})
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
