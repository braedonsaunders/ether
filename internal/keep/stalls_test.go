package keep

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// stallWorld is adds of torrents on accounts, and what readings say of them.
type stallWorld struct {
	t     *testing.T
	s     *Store
	db    *sql.DB
	clock *testClock
	jobs  int64
}

func newStallWorld(t *testing.T) *stallWorld {
	s, db, clock := newTestStore(t)
	return &stallWorld{t: t, s: s, db: db, clock: clock}
}

// begin starts a new title's job and its add of hash on account.
func (w *stallWorld) begin(account, hash string) (Job, Dispatch, error) {
	w.jobs++
	j := runningJob(w.t, w.s, w.clock, w.jobs)
	d := dispatchFor(j, account, hash)
	d.ClaimID += fmt.Sprint(w.jobs)
	d, err := w.s.BeginDispatch(w.t.Context(), d)
	return j, d, err
}

// follow is a begun add whose item or queue entry is known, and whose job
// waits for it.
func (w *stallWorld) follow(account, hash, item, queue string) (Job, Dispatch) {
	w.t.Helper()
	j, d, err := w.begin(account, hash)
	check(w.t, err)
	must(w.db.ExecContext(w.t.Context(), `UPDATE keep_dispatches SET state=?,item_id=?,queue_id=?,charged=1 WHERE dispatch_id=?`, DispatchPending, item, queue, d.ID))
	asJob(w.t, w.s, must(w.s.Job(w.t.Context(), j.ID)), JobParked, w.clock.db)
	return j, d
}

// read settles d from a reading now of its item, whatever is due.
func (w *stallWorld) read(d Dispatch, item ItemState, id, queue string, m Motion) (open bool) {
	w.t.Helper()
	must(w.db.ExecContext(w.t.Context(), `UPDATE keep_dispatches SET read_at=? WHERE dispatch_id=?`, ms(w.clock.db), d.ID))
	must(w.s.SettleDispatch(w.t.Context(), leader, Settlement{DispatchID: d.ID,
		Reading: Reading{State: ReadLookup, At: w.clock.db, Item: item, ItemID: id, QueueID: queue, Motion: m}}, park))
	_, open = openRow(w.t, w.db, d.ID)
	return open
}

func (w *stallWorld) pass(d time.Duration) { w.clock.db = w.clock.db.Add(d) }

func (w *stallWorld) last(j Job) Attempt {
	w.t.Helper()
	a := must(w.s.Job(w.t.Context(), j.ID)).Attempts
	if len(a) == 0 {
		return Attempt{}
	}
	return a[len(a)-1]
}

func (w *stallWorld) count(table string) (n int) {
	check(w.t, w.db.QueryRowContext(w.t.Context(), `SELECT COUNT(*) FROM `+table).Scan(&n))
	return n
}

func at(state string, progress float64) Motion {
	return Motion{State: state, Told: true, Progress: int64(progress * 1e6)}
}

// TestTransferStalls: when an unfinished item counts as standing still. Each
// step is the hours since the last reading and what the reading shows; the
// last one decides.
func TestTransferStalls(t *testing.T) {
	type step struct {
		after time.Duration
		m     Motion
	}
	every := func(h time.Duration, n int, m Motion) (out []step) {
		for range n {
			out = append(out, step{h * time.Hour, m})
		}
		return out
	}
	down, told, waits, unknown := Motion{State: MotionTransferring}, at(MotionTransferring, 0.5), at(MotionWaiting, 0), at(MotionUnknown, 0.5)
	for _, tc := range []struct {
		name  string
		steps []step
		want  bool
	}{
		{"a day", every(6, 5, told), true},
		{"a day less one reading", every(6, 4, told), false},
		{"at zero", every(6, 5, at(MotionTransferring, 0)), true},
		{"said to be complete, and unfinished", every(6, 5, at(MotionTransferring, 100)), true},
		{"a day of readings every few minutes", append(every(1, 24, told), step{time.Hour, told}), true},
		{"two readings a day apart", []step{{0, told}, {24 * time.Hour, told}}, false},
		{"a day and three readings, close together at the end", []step{{0, told}, {23 * time.Hour, told}, {time.Hour, told}}, false},
		{"moved a little", append(every(6, 4, told), append(every(6, 1, at(MotionTransferring, 0.51)), every(6, 3, at(MotionTransferring, 0.51))...)...), false},
		{"a day after it moved", append(every(6, 3, told), every(6, 5, at(MotionTransferring, 0.51))...), true},
		{"another state", append(every(6, 4, told), every(6, 4, at(MotionWaiting, 0.5))...), false},
		{"a day without a reading in between", append(every(6, 3, told), append([]step{{25 * time.Hour, told}}, every(6, 3, told)...)...), false},
		{"no progress told, a day", every(6, 5, down), false},
		{"no progress told, two days", every(6, 9, down), true},
		{"progress no longer told", append(every(6, 4, told), every(6, 5, down)...), false},
		{"waits for its turn, a day at zero", every(6, 8, waits), false},
		{"two days", every(6, 9, waits), true},
		{"it gets its turn after two days less one reading", append(every(6, 8, waits), every(6, 4, at(MotionTransferring, 0))...), false},
		{"nobody says what it does, a day at one progress", every(6, 8, unknown), false},
		{"two days at one progress", every(6, 9, unknown), true},
		{"nobody says what it does, and it moves", append(every(6, 8, unknown), every(6, 8, at(MotionUnknown, 0.6))...), false},
		{"nothing is known of it, two days", every(6, 9, Motion{State: MotionUnknown}), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now, got := testEpoch, false
			var item transfer
			for i, s := range tc.steps {
				now = now.Add(s.after)
				item, _ = item.next(s.m, ms(now))
				got = item.stalled(ms(now))
				if got && i < len(tc.steps)-1 && tc.name != "a day of readings every few minutes" {
					t.Errorf("stalled at reading %d", i+1)
				}
			}
			if got != tc.want {
				t.Errorf("stalled %v, want %v", got, tc.want)
			}
		})
	}
}

// TestTransferReadings: readings close together write nothing, a restart
// forgets nothing, and a queue entry that becomes a torrent is the same item.
func TestTransferReadings(t *testing.T) {
	w := newStallWorld(t)
	_, d := w.follow("a", hashA, "", "Q1")
	w.pass(6 * time.Hour)
	start := w.clock.db
	for _, step := range []struct {
		at          time.Duration
		item, queue string
		progress    float64
		want        string
	}{
		{0, "", "Q1", .1, "0s 1 0s 100000"},
		{time.Hour, "", "Q1", .1, "0s 1 0s 100000"},
		{5 * time.Hour, "T1", "Q1", .1, "0s 2 5h0m0s 100000"},
		{6 * time.Hour, "T1", "", .2, "6h0m0s 1 6h0m0s 200000"},
	} {
		w.clock.db = start.Add(step.at)
		w.s = w.clock.store(w.db)
		w.read(d, ItemTransfer, step.item, step.queue, at(MotionTransferring, step.progress))
		var since, read int64
		var n, progress int
		check(t, w.db.QueryRowContext(t.Context(), `SELECT motion_since,motion_readings,motion_read_at,motion_progress FROM keep_dispatches`).Scan(&since, &n, &read, &progress))
		if got := fmt.Sprint(time.Duration(since-ms(start))*time.Millisecond, n, time.Duration(read-ms(start))*time.Millisecond, progress); got != step.want {
			t.Errorf("after %v: %s, want %s", step.at, got, step.want)
		}
	}
}

// TestStalledAddCloses: an add whose own item stands still for a day ends,
// is told as stalled, and keeps its torrent off that account alone.
func TestStalledAddCloses(t *testing.T) {
	for _, tc := range []struct{ name, item, queue, then string }{{"a torrent", "T1", "", ""}, {"a queue entry", "", "Q1", ""}, {"a queue entry that becomes a torrent", "", "Q1", "T1"}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newStallWorld(t)
			j, d := w.follow("a", hashA, tc.item, tc.queue)
			for reading := range 5 {
				w.pass(6 * time.Hour)
				w.s = w.clock.store(w.db) // a restart forgets nothing
				if reading == 2 && tc.then != "" {
					tc.item = tc.then // of the same entry (byHash)
				} else if reading == 3 && tc.then != "" {
					tc.queue = ""
				}
				if open := w.read(d, ItemTransfer, tc.item, tc.queue, at(MotionTransferring, 0.4)); open != (reading < 4) {
					t.Fatalf("reading %d: open %v", reading+1, open)
				}
			}
			if a := w.last(j); a.Outcome != attemptStalled || a.Account != "a" || a.Content != hashA {
				t.Errorf("attempt %+v", a)
			}
			var result string
			check(t, w.db.QueryRowContext(t.Context(), `SELECT result FROM keep_history WHERE event=? ORDER BY id DESC LIMIT 1`, EventAddEnded).Scan(&result))
			if result != attemptStalled {
				t.Errorf("history %q", result)
			}
			ended := w.clock.db
			_, _, err := w.begin("a", hashA)
			var no *ExcludedError
			if !errors.As(err, &no) || !no.Until.Equal(ended.Add(ExcludedFor)) {
				t.Errorf("sent there again: %v", err)
			}
			if n := w.count("keep_dispatches"); n != 0 {
				t.Errorf("a refused add left %d rows", n)
			}
			for _, other := range [][2]string{{"b", hashA}, {"a", hashB}} {
				if _, _, err := w.begin(other[0], other[1]); err != nil {
					t.Errorf("%v: %v", other, err)
				}
			}
			w.clock.db = ended.Add(ExcludedFor)
			if _, _, err := w.begin("a", hashA); err != nil {
				t.Errorf("after the time: %v", err)
			}
		})
	}
}

// TestStalledAddWaits: what else an open add waits for is not a stall, however
// long it lasts.
func TestStalledAddWaits(t *testing.T) {
	for _, tc := range []struct {
		name string
		read func(w *stallWorld, d Dispatch, n int) bool
	}{
		{"it moves", func(w *stallWorld, d Dispatch, n int) bool {
			return w.read(d, ItemTransfer, "T1", "", at(MotionTransferring, float64(n)/100))
		}},
		{"nothing is told of it", func(w *stallWorld, d Dispatch, _ int) bool {
			return w.read(d, ItemTransfer, "T1", "", Motion{})
		}},
		{"it failed, in a reading from before the last one", func(w *stallWorld, d Dispatch, n int) bool {
			w.read(d, ItemTransfer, "T1", "", at(MotionTransferring, float64(n)/100))
			must(w.s.SettleDispatch(w.t.Context(), leader, Settlement{DispatchID: d.ID, Reading: Reading{State: ReadLookup, At: w.clock.db, Item: ItemFailed, ItemID: "T1"}}, park))
			_, open := openRow(w.t, w.db, d.ID)
			return open
		}},
		{"the readings fail", func(w *stallWorld, d Dispatch, _ int) bool {
			must(w.db.ExecContext(w.t.Context(), `UPDATE keep_dispatches SET read_at=? WHERE dispatch_id=?`, ms(w.clock.db), d.ID))
			must(w.s.SettleDispatch(w.t.Context(), leader, Settlement{DispatchID: d.ID, Reading: Reading{State: ReadFailed, At: w.clock.db, Item: ItemTransfer, ItemID: "T1", Motion: at(MotionTransferring, .4)}}, park))
			_, open := openRow(w.t, w.db, d.ID)
			return open
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newStallWorld(t)
			_, d := w.follow("a", hashA, "T1", "")
			for n := range 16 {
				w.pass(6 * time.Hour)
				if !tc.read(w, d, n) {
					t.Fatalf("closed at reading %d", n+1)
				}
			}
		})
	}
}

// TestStalledAtOnce: of many adds that stand still on one account, a few
// close within some hours. Another account has a count of its own.
func TestStalledAtOnce(t *testing.T) {
	w := newStallWorld(t)
	adds := map[string][]Dispatch{}
	for i := range 12 {
		_, d := w.follow("a", fmt.Sprintf("%040x", i+1), fmt.Sprint("T", i), "")
		adds["a"] = append(adds["a"], d)
	}
	_, d := w.follow("b", hashA, "T", "")
	adds["b"] = append(adds["b"], d)
	read := func(account string) (open int) {
		for _, d := range adds[account] {
			row, ok := openRow(t, w.db, d.ID)
			if ok && w.read(d, ItemTransfer, row.ItemID, "", at(MotionTransferring, .4)) {
				open++
			}
		}
		return open
	}
	for reading, want := range []int{12, 12, 12, 12, 7, 2, 0} {
		w.pass(6 * time.Hour)
		if got := read("a"); got != want {
			t.Errorf("reading %d: %d still open, want %d", reading+1, got, want)
		}
		if open := read("b"); (open == 1) != (reading < 4) {
			t.Errorf("reading %d: the other account has %d open", reading+1, open)
		}
	}
}

// TestFailedThere: only the account's own word about an item says something
// of the account. Any other end spends the release for the job, as before.
func TestFailedThere(t *testing.T) {
	for _, tc := range []struct {
		name    string
		in      Settlement
		account bool
		outcome string
	}{
		{"listed as failed", Settlement{Reading: Reading{State: ReadLookup, Item: ItemFailed, ItemID: "T1"}}, true, attemptFailed},
		{"of a torrent that was a queue entry", Settlement{Reading: Reading{State: ReadLookup, Item: ItemFailed, ItemID: "T2", QueueID: "Q1"}}, true, attemptFailed},
		{"of no use", Settlement{Reading: Reading{State: ReadLookup, Item: ItemUnusable, ItemID: "T1"}}, false, attemptFailed},
		{"gone", Settlement{Reading: Reading{State: ReadLookup, Item: ItemAbsent}}, false, "not-arrived"},
		{"no account", Settlement{Reading: Reading{State: ReadLookup, Item: ItemNoAccount}}, false, "no-account"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newStallWorld(t)
			j, d := w.follow("a", hashA, "T1", "")
			if tc.in.Reading.ItemID == "T2" {
				j, d = w.follow("a", hashB, "", "Q1")
				w.pass(time.Hour)
				w.read(d, ItemTransfer, "", "Q1", at(MotionWaiting, 0))
			}
			w.pass(6 * time.Hour)
			tc.in.DispatchID, tc.in.Reading.At = d.ID, w.clock.db
			must(w.s.SettleDispatch(t.Context(), leader, tc.in, park))
			if _, open := openRow(t, w.db, d.ID); open {
				t.Fatal("still open")
			}
			a := w.last(j)
			if a.Outcome != tc.outcome || (a.Account == "a") != tc.account {
				t.Errorf("attempt %+v", a)
			}
			if got := Spent([]Attempt{a}, "rel", d.ContentKey); got == tc.account {
				t.Errorf("spent %v", got)
			}
			if _, _, err := w.begin("a", d.ContentKey); (err != nil) != tc.account {
				t.Errorf("sent there again: %v", err)
			}
		})
	}
}

// TestNotShownIsNoFailureThere: an add that ends because no reading shows it,
// and none can say that it is not there, spends its release for the job. It
// says nothing about the account, and ends nothing known of it.
func TestNotShownIsNoFailureThere(t *testing.T) {
	for _, item := range []string{"", "T1"} {
		for _, before := range []bool{false, true} { // it stalled there once
			t.Run(fmt.Sprintf("item %q, stalled before %v", item, before), func(t *testing.T) {
				w := newStallWorld(t)
				if before {
					check(t, w.s.exclude(t.Context(), "a", hashA, attemptStalled, w.clock.db))
					w.pass(ExcludedFor)
				}
				var j Job
				var d Dispatch
				if item != "" {
					j, d = w.follow("a", hashA, item, "")
					for range 2 { // short of a stall
						w.pass(6 * time.Hour)
						w.read(d, ItemTransfer, item, "", at(MotionTransferring, 0.4))
					}
				} else {
					var err error
					j, d, err = w.begin("a", hashA)
					check(t, err)
					asJob(t, w.s, must(w.s.Job(t.Context(), j.ID)), JobParked, w.clock.db)
				}
				open := true
				for n := 0; open; n++ {
					if n == 10 {
						t.Fatal("still open")
					}
					w.pass(6 * time.Hour)
					must(w.db.ExecContext(t.Context(), `UPDATE keep_dispatches SET read_at=? WHERE dispatch_id=?`, ms(w.clock.db), d.ID))
					must(w.s.SettleDispatch(t.Context(), leader, Settlement{DispatchID: d.ID, Reading: Reading{State: ReadPartial, At: w.clock.db}}, park))
					_, open = openRow(t, w.db, d.ID)
				}
				if a := w.last(j); a.Outcome != attemptFailed || a.Account != "" || !Spent([]Attempt{a}, "rel", hashA) {
					t.Errorf("attempt %+v", a)
				}
				x, known := must(w.s.Exclusions(t.Context(), Job{}, []string{"a"}, []string{hashA}, w.clock.db))[OpenContent{ContentKey: hashA, AccountFP: "a"}]
				if known != before || before && (!x.Over || x.Reason != attemptStalled) {
					t.Errorf("known %v: %+v", known, x)
				}
			})
		}
	}
}

// TestReceiptFailedThere: an answer to the add says that the account failed
// the item only when it is marked so.
func TestReceiptFailedThere(t *testing.T) {
	for _, listed := range []bool{false, true} {
		w := newStallWorld(t)
		j, d, err := w.begin("a", hashA)
		check(t, err)
		must(w.s.SettleDispatch(t.Context(), inline(must(w.s.Job(t.Context(), j.ID))), Settlement{DispatchID: d.ID,
			Receipt: Receipt{Outcome: ReceiptFailed, ItemID: "T1", ClaimID: d.ClaimID, Origin: ClaimOriginCreated, Proof: ClaimProofStrong, Listed: listed}}, park))
		if a := w.last(j); a.Outcome != attemptFailed || (a.Account != "") != listed {
			t.Errorf("listed %v: attempt %+v", listed, a)
		}
		if n := w.count("keep_exclusions"); (n == 1) != listed {
			t.Errorf("listed %v: %d exclusions", listed, n)
		}
	}
}

// TestExclusionStartsAgain: every failure starts the time again. A copy that
// arrives ends it, once: what comes later does not keep its row any longer.
func TestExclusionStartsAgain(t *testing.T) {
	w := newStallWorld(t)
	ctx := t.Context()
	on := OpenContent{ContentKey: hashA, AccountFP: "a"}
	know := func() (Exclusion, bool) {
		x, ok := must(w.s.Exclusions(ctx, Job{}, []string{"a"}, []string{hashA}, w.clock.db))[on]
		return x, ok
	}
	check(t, w.s.exclude(ctx, "a", hashA, attemptFailed, w.clock.db))
	w.pass(48 * time.Hour)
	check(t, w.s.exclude(ctx, "a", hashA, attemptStalled, w.clock.db))
	if x, _ := know(); !x.Until.Equal(w.clock.db.Add(ExcludedFor)) || x.Over {
		t.Errorf("after a second failure: %+v", x)
	}
	w.pass(ExcludedFor)
	if x, ok := know(); !ok || !x.Over {
		t.Errorf("a stall after its time: %+v", x)
	}
	check(t, w.s.Arrived(ctx, hashA, []string{"a"}))
	arrived := w.clock.db
	if x, ok := know(); ok {
		t.Errorf("a finished copy: %+v", x)
	}
	w.pass(60 * 24 * time.Hour)
	check(t, w.s.Arrived(ctx, hashA, []string{"a"}))
	var until int64
	check(t, w.db.QueryRowContext(ctx, `SELECT until FROM keep_exclusions`).Scan(&until))
	if until != ms(arrived) {
		t.Errorf("the next copy moved the end to %v", fromMS(until))
	}
}

// TestNewItemEndsExclusion: what stood still on an account counts until an add
// has made a new item there. An add that made none leaves it.
func TestNewItemEndsExclusion(t *testing.T) {
	made := func(item, queue string, origin ClaimOrigin) Settlement {
		return Settlement{Receipt: Receipt{Outcome: ReceiptPending, ItemID: item, QueueID: queue, Origin: origin}}
	}
	for _, tc := range []struct {
		name string
		in   *Settlement // nil: the add is begun, and no more is known of it
		ends bool
	}{
		{"begun", nil, false},
		{"not sent", &Settlement{Receipt: Receipt{Outcome: ReceiptUnsent}}, false},
		{"no answer", &Settlement{Receipt: Receipt{Outcome: ReceiptUncertain}}, false},
		{"the account has it", &Settlement{Receipt: Receipt{Outcome: ReceiptRejected}, Held: true}, false},
		{"the account is full", &Settlement{Receipt: Receipt{Outcome: ReceiptRejected}, FullUntil: time.Now().Add(HeldFor)}, false},
		{"refused", &Settlement{Receipt: Receipt{Outcome: ReceiptRejected}}, false},
		{"an item that was there", new(made("T1", "", ClaimOriginReused)), false},
		{"a new item", new(made("T1", "", ClaimOriginCreated)), true},
		{"an item, nothing told of its origin", new(made("T1", "", ClaimOriginUnknown)), true},
		{"a queue entry", new(made("", "Q1", ClaimOriginUnknown)), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newStallWorld(t)
			ctx := t.Context()
			check(t, w.s.exclude(ctx, "a", hashA, attemptStalled, w.clock.db))
			w.pass(ExcludedFor)
			j, d, err := w.begin("a", hashA)
			check(t, err)
			if tc.in != nil {
				tc.in.DispatchID, tc.in.Receipt.ClaimID = d.ID, d.ClaimID
				must(w.s.SettleDispatch(ctx, inline(must(w.s.Job(ctx, j.ID))), *tc.in, park))
			}
			x, known := must(w.s.Exclusions(ctx, Job{}, []string{"a"}, []string{hashA}, w.clock.db))[OpenContent{ContentKey: hashA, AccountFP: "a"}]
			if known == tc.ends || known && (!x.Over || x.Reason != attemptStalled) {
				t.Errorf("known %v: %+v", known, x)
			}
		})
	}
}

// TestPickPassesExclusion: a pick by hand passes what other jobs met, once:
// its own failure on an account ends it there, and only there.
func TestPickPassesExclusion(t *testing.T) {
	w := newStallWorld(t)
	ctx := t.Context()
	check(t, w.s.exclude(ctx, "a", hashA, attemptFailed, w.clock.db))
	j := Job{Reason: ReasonPicked}
	ask := func(account string) error {
		return w.s.excluded(ctx, j, Dispatch{AccountFP: account, ReleaseID: "rel", ContentKey: hashA}, w.clock.db)
	}
	check(t, ask("a"))
	j.Attempts = []Attempt{{ReleaseID: "rel", Outcome: attemptFailed, Content: hashA, Account: "a"}, {ReleaseID: "rel", Outcome: "refused", Content: hashA}}
	var no *ExcludedError
	if err := ask("a"); !errors.As(err, &no) || !no.Until.IsZero() {
		t.Error(err)
	}
	check(t, ask("b"))
	j.Reason = ""
	if err := ask("a"); !errors.As(err, &no) || no.Until.IsZero() {
		t.Error(err)
	}
}

// TestSpentAcrossVersions: attempts stored before accounts were recorded keep
// their meaning, and an older server reads the new ones as spent.
func TestSpentAcrossVersions(t *testing.T) {
	var old []Attempt
	check(t, json.Unmarshal([]byte(`[{"release_id":"rel","outcome":"failed","content":"`+hashA+`"}]`), &old))
	if !Spent(old, "rel", hashA) {
		t.Error("an old failure no longer spends the release")
	}
	data := must(json.Marshal([]Attempt{{ReleaseID: "rel", Outcome: attemptFailed, Content: hashA, Account: "a"}}))
	var asOld []struct {
		Outcome string `json:"outcome"`
	}
	check(t, json.Unmarshal(data, &asOld))
	if asOld[0].Outcome != "failed" {
		t.Errorf("an older server reads %s", data)
	}
}

// TestPruneExclusions: rows that ended long ago go, in portions.
func TestPruneExclusions(t *testing.T) {
	w := newStallWorld(t)
	ctx := t.Context()
	fill := func(n int, until time.Time) {
		for i := range n {
			must(w.db.ExecContext(ctx, `INSERT INTO keep_exclusions(account_fp,content_key,reason,stalled_at,until) VALUES('a',?,'stalled',0,?)`, fmt.Sprint(ms(until), i), ms(until)))
		}
	}
	fill(501, w.clock.db.Add(-exclusionKept))
	fill(2, w.clock.db.Add(time.Second-exclusionKept))
	for i, want := range []bool{true, false} {
		if more := must(w.s.PruneExclusions(ctx)); more != want {
			t.Errorf("step %d: more %v", i+1, more)
		}
	}
	if n := w.count("keep_exclusions"); n != 2 {
		t.Errorf("%d left", n)
	}
	if _, err := w.s.AsLeader("gone", 7).PruneExclusions(ctx); !errors.Is(err, ErrNotLeader) {
		t.Error(err)
	}
}

// TestStallsBeforeStep: without the tables nothing is asked, remembered or
// closed, and nothing fails.
func TestStallsBeforeStep(t *testing.T) {
	w := newStallWorld(t)
	ctx := t.Context()
	for _, column := range []string{"motion", "motion_progress", "motion_since", "motion_readings", "motion_read_at"} {
		must(w.db.ExecContext(ctx, `ALTER TABLE keep_dispatches DROP COLUMN `+column))
	}
	must(w.db.ExecContext(ctx, `DROP TABLE keep_exclusions`))
	must(w.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE component='keep' AND version=?`, stallStep))
	appliedSteps.Range(func(k, _ any) bool {
		if s := k.(appliedStep); s.version == stallStep {
			appliedSteps.Delete(k)
		}
		return true
	})
	j, d := w.follow("a", hashA, "T1", "")
	for range 8 {
		w.pass(6 * time.Hour)
		if !w.read(d, ItemTransfer, "T1", "", at(MotionTransferring, .4)) {
			t.Fatal("closed")
		}
	}
	if w.read(d, ItemFailed, "T1", "", Motion{}) {
		t.Error("a failed add stays open")
	}
	if a := w.last(j); a.Outcome != attemptFailed || a.Account != "" || !Spent([]Attempt{a}, "rel", hashA) {
		t.Errorf("attempt %+v: the same job may send it there again", a)
	}
	if _, _, err := w.begin("a", hashA); err != nil {
		t.Error(err)
	}
	if more, err := w.s.PruneExclusions(ctx); more || err != nil {
		t.Error(more, err)
	}
	if out, err := w.s.Exclusions(ctx, Job{}, []string{"a"}, []string{hashA}, w.clock.db); len(out) != 0 || err != nil {
		t.Error(out, err)
	}
	check(t, w.s.Arrived(ctx, hashA, []string{"a"}))
}

// TestExclusions: what a job reads before it asks is what the gate of its
// add says (excluded).
func TestExclusions(t *testing.T) {
	w := newStallWorld(t)
	ctx := t.Context()
	stalled := strings.Repeat("5", 40)
	check(t, w.s.exclude(ctx, "a", hashA, attemptFailed, w.clock.db))
	check(t, w.s.exclude(ctx, "a", stalled, attemptStalled, w.clock.db))
	end := w.clock.db.Add(ExcludedFor)
	other := strings.Repeat("b", 40)
	own := Job{Reason: ReasonPicked, Attempts: []Attempt{{ReleaseID: "rel", Outcome: attemptStalled, Content: hashA, Account: "a"}}}
	for _, tc := range []struct {
		name string
		job  Job
		now  time.Time
		want map[OpenContent]Exclusion
	}{
		{"a title", Job{}, end.Add(-time.Millisecond), map[OpenContent]Exclusion{{ContentKey: hashA, AccountFP: "a"}: {Until: end, Reason: attemptFailed}, {ContentKey: stalled, AccountFP: "a"}: {Until: end, Reason: attemptStalled}}},
		{"at the end", Job{}, end, map[OpenContent]Exclusion{{ContentKey: stalled, AccountFP: "a"}: {Until: end, Reason: attemptStalled, Over: true}}},
		{"the clock went back", Job{}, testEpoch.Add(-time.Hour), map[OpenContent]Exclusion{{ContentKey: hashA, AccountFP: "a"}: {Until: end, Reason: attemptFailed}, {ContentKey: stalled, AccountFP: "a"}: {Until: end, Reason: attemptStalled}}},
		{"a pick that did not meet it", Job{Reason: ReasonPicked}, testEpoch, map[OpenContent]Exclusion{{ContentKey: hashA, AccountFP: "a"}: {Until: end, Reason: attemptFailed, Passed: true}, {ContentKey: stalled, AccountFP: "a"}: {Until: end, Reason: attemptStalled, Passed: true}}},
		{"a pick that did", own, testEpoch, map[OpenContent]Exclusion{{ContentKey: hashA, AccountFP: "a"}: {Reason: attemptStalled}, {ContentKey: stalled, AccountFP: "a"}: {Until: end, Reason: attemptStalled, Passed: true}}},
		{"the same, after the end", own, end, map[OpenContent]Exclusion{{ContentKey: hashA, AccountFP: "a"}: {Reason: attemptStalled}, {ContentKey: stalled, AccountFP: "a"}: {Until: end, Reason: attemptStalled, Passed: true, Over: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w.clock.db = tc.now
			contents := []string{hashA, other, stalled}
			for i := range 600 { // more than one question
				contents = append(contents, fmt.Sprintf("%040x", i))
			}
			got := must(w.s.Exclusions(ctx, tc.job, []string{"a", "b"}, contents, tc.now))
			if len(got) != len(tc.want) {
				t.Errorf("%v, want %v", got, tc.want)
			}
			for _, on := range []OpenContent{{ContentKey: hashA, AccountFP: "a"}, {ContentKey: hashA, AccountFP: "b"}, {ContentKey: other, AccountFP: "a"}, {ContentKey: stalled, AccountFP: "a"}} {
				x, ok := got[on]
				if want := tc.want[on]; !x.Until.Equal(want.Until) || x.Passed != want.Passed || x.Reason != want.Reason || x.Over != want.Over {
					t.Errorf("%v: %v, want %v", on, x, want)
				}
				if gate := w.s.excluded(ctx, tc.job, Dispatch{AccountFP: on.AccountFP, ReleaseID: "rel", ContentKey: on.ContentKey}, tc.now); (gate != nil) != (ok && !x.Passed && !x.Over) {
					t.Errorf("%v: read as %v %v, the add gets %v", on, ok, x, gate)
				}
			}
		})
	}
}

// TestArrived: a finished copy ends the exclusion where it is, for its
// torrent, and only under the leadership of the pass.
func TestArrived(t *testing.T) {
	w := newStallWorld(t)
	ctx := t.Context()
	other := strings.Repeat("b", 40)
	for _, d := range []Dispatch{{AccountFP: "a", ContentKey: hashA}, {AccountFP: "b", ContentKey: hashA}, {AccountFP: "c", ContentKey: hashA}, {AccountFP: "a", ContentKey: other}} {
		check(t, w.s.exclude(ctx, d.AccountFP, d.ContentKey, attemptFailed, w.clock.db))
	}
	if err := w.s.AsLeader("gone", 7).Arrived(ctx, hashA, []string{"c"}); !errors.Is(err, ErrNotLeader) {
		t.Error(err)
	}
	check(t, w.s.Arrived(ctx, hashA, []string{"a", "b"}))
	left := must(w.s.Exclusions(ctx, Job{}, []string{"a", "b", "c"}, []string{hashA, other}, w.clock.db))
	_, c := left[OpenContent{ContentKey: hashA, AccountFP: "c"}]
	_, o := left[OpenContent{ContentKey: other, AccountFP: "a"}]
	if len(left) != 2 || !c || !o {
		t.Errorf("left %v", left)
	}
}

// TestStallPlans: each question goes through every column of its key or its
// index, on a server with a single account. There are many rows, as
// PostgreSQL rightly reads a table of a few pages whole.
func TestStallPlans(t *testing.T) {
	w := newStallWorld(t)
	ctx := context.Background()
	must(w.db.ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<50000)
 INSERT INTO keep_exclusions(account_fp,content_key,reason,stalled_at,until) SELECT 'a','c'||CAST(i AS TEXT),CASE WHEN i%2=0 THEN 'stalled' ELSE 'failed' END,CASE WHEN i%2=0 THEN i END,i FROM n`))
	must(w.db.ExecContext(ctx, "ANALYZE keep_exclusions"))
	search := []any{"a"}
	for i := range 100 {
		search = append(search, fmt.Sprint("c", 7*i))
	}
	for _, q := range []struct {
		name, columns, query string
		args                 []any
	}{
		{"one exclusion", "account_fp content_key", excludedSQL, []any{"a", "c1", 1}},
		{"exclusions of a search", "account_fp content_key", exclusionsSQL(100), search},
		{"stalls of an account", "account_fp stalled_at", stallsSQL, []any{"a", 49990}},
		{"the end of an exclusion", "account_fp content_key", endSQL + "?,?)", []any{1, "c1", "a", "b"}},
		{"old exclusions", "until", pruneExcluded, []any{5, 10}},
	} {
		plan := explain(t, w.db, q.query, q.args)
		if !searches(plan, strings.Fields(q.columns)) {
			t.Errorf("%s: %s", q.name, plan)
		}
	}
}

// searches reports that a step of plan searches an index by all of columns.
func searches(plan string, columns []string) bool {
	return slices.ContainsFunc(strings.Split(plan, "\n"), func(line string) bool {
		_, by, ok := strings.Cut(line, "Index Cond: ") // PostgreSQL
		if !ok && strings.Contains(line, "SEARCH ") {
			_, by, ok = strings.Cut(line, " (")
		}
		return ok && !slices.ContainsFunc(columns, func(c string) bool { return !strings.Contains(by, c) })
	})
}

// TestStallAllowance: five torrents that stalled on an account within six
// hours are the most, whatever became of them since.
func TestStallAllowance(t *testing.T) {
	hashes := func(i int) string { return fmt.Sprintf("%040x", i+1) }
	arrive := func(w *stallWorld, i int) { check(w.t, w.s.Arrived(w.t.Context(), hashes(i), []string{"a"})) }
	for _, tc := range []struct {
		name string
		then func(*stallWorld)
		want bool // another one may stall
	}{
		{"all five last", func(*stallWorld) {}, false},
		{"one arrives", func(w *stallWorld) { arrive(w, 0) }, false},
		{"one arrives, and its torrent fails later", func(w *stallWorld) {
			arrive(w, 0)
			check(w.t, w.s.exclude(w.t.Context(), "a", hashes(0), attemptFailed, w.clock.db))
		}, false},
		{"all arrive", func(w *stallWorld) {
			for i := range 5 {
				arrive(w, i)
			}
		}, false},
		{"one arrives, then a clean-up", func(w *stallWorld) {
			arrive(w, 0)
			must(w.s.PruneExclusions(w.t.Context()))
		}, false},
		{"one of them failed, and did not stall", func(w *stallWorld) {
			must(w.db.ExecContext(w.t.Context(), `DELETE FROM keep_exclusions WHERE content_key=?`, hashes(0)))
			check(w.t, w.s.exclude(w.t.Context(), "a", hashes(0), attemptFailed, w.clock.db))
		}, true},
		{"six hours later", func(w *stallWorld) { w.pass(stallsWithin) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newStallWorld(t)
			_, d := w.follow("a", hashA, "T1", "")
			for range 4 {
				w.pass(6 * time.Hour)
				w.read(d, ItemTransfer, "T1", "", at(MotionTransferring, 40))
			}
			w.pass(5 * time.Hour)
			for i := range 5 {
				check(t, w.s.exclude(t.Context(), "a", hashes(i), attemptStalled, w.clock.db))
			}
			tc.then(w)
			w.pass(2 * time.Hour)
			if tc.name == "six hours later" {
				w.pass(-2 * time.Hour)
			}
			if open := w.read(d, ItemTransfer, "T1", "", at(MotionTransferring, 40)); open == tc.want {
				t.Errorf("open: %v", open)
			}
		})
	}
}

// TestNoteAttempts: what a step's notes add to a history, and what they never
// hide.
func TestNoteAttempts(t *testing.T) {
	now := testEpoch
	until := now.Add(HeldFor)
	note := func(outcome string) Attempt { return Attempt{ReleaseID: "rel", Outcome: outcome, Content: hashA} }
	on := func(outcome, account string) Attempt {
		a := note(outcome)
		a.Account = account
		return a
	}
	held := func(until time.Time) Attempt { return HeldNote("rel", hashA, until) }
	fill := func(n int, outcome string) (out []Attempt) {
		for i := range n {
			a := Attempt{ReleaseID: fmt.Sprint("old", i), Outcome: outcome, Content: fmt.Sprintf("%040x", 1000+i)}
			if outcome == attemptHeld {
				a.Until = ms(now) // over
			}
			out = append(out, a)
		}
		return out
	}
	join := func(parts ...[]Attempt) []Attempt { return slices.Concat(parts...) }
	for _, tc := range []struct {
		name          string
		history, step []Attempt
		added         []Attempt
		lost          int // the oldest notes gone from the history
	}{
		{"seen", nil, []Attempt{note("not-held")}, []Attempt{note("not-held")}, 0},
		{"seen again", []Attempt{note("not-held")}, []Attempt{note("not-held")}, nil, 0},
		{"seen while passed over", []Attempt{held(until)}, []Attempt{note("not-held"), note("pending"), note("unreadable"), note("missing")}, nil, 0},
		{"seen once that is over", []Attempt{held(now)}, []Attempt{note("not-held")}, []Attempt{note("not-held")}, 0},
		{"another torrent while passed over", []Attempt{held(until)}, []Attempt{{ReleaseID: "rel", Outcome: "not-held", Content: "b"}}, []Attempt{{ReleaseID: "rel", Outcome: "not-held", Content: "b"}}, 0},
		{"seen after a failure there", []Attempt{on(attemptFailed, "a")}, []Attempt{note("not-held")}, nil, 0},
		{"seen after a stall there", []Attempt{on(attemptStalled, "a")}, []Attempt{note("not-held")}, nil, 0},
		{"seen after a failure and a hold that is over", []Attempt{on(attemptFailed, "a"), held(now)}, []Attempt{note("not-held")}, nil, 0},
		{"passed over again, for longer", []Attempt{held(now)}, []Attempt{held(until)}, []Attempt{held(until)}, 0},
		{"refused while passed over", []Attempt{held(until)}, []Attempt{note("refused")}, []Attempt{note("refused")}, 0},
		{"gone while passed over", []Attempt{held(until)}, []Attempt{note(attemptGone)}, []Attempt{note(attemptGone)}, 0},
		{"gone after a failure there", []Attempt{on(attemptFailed, "a")}, []Attempt{note(attemptGone)}, []Attempt{note(attemptGone)}, 0},
		{"the same on another account", []Attempt{on(attemptFailed, "a")}, []Attempt{on(attemptFailed, "b")}, []Attempt{on(attemptFailed, "b")}, 0},
		{"the same on the same account", []Attempt{on(attemptFailed, "a")}, []Attempt{on(attemptFailed, "a")}, nil, 0},
		{"spent", []Attempt{note("refused")}, []Attempt{note("not-held"), held(until)}, nil, 0},
		{"full, seen", fill(256, "not-held"), []Attempt{note("not-held")}, nil, 0},
		{"full, passed over", fill(256, "not-held"), []Attempt{held(until)}, []Attempt{held(until)}, 1},
		{"full, failed there", fill(256, "not-held"), []Attempt{on(attemptFailed, "a")}, []Attempt{on(attemptFailed, "a")}, 1},
		{"full, gone", fill(256, "not-held"), []Attempt{note(attemptGone)}, []Attempt{note(attemptGone)}, 0},
		{"full of holds that are over", fill(256, attemptHeld), []Attempt{held(until)}, []Attempt{held(until)}, 1},
		{"full of refusals, passed over", fill(256, "refused"), []Attempt{held(until)}, nil, 0},
		{"full of refusals, failed there", fill(256, "refused"), []Attempt{on(attemptFailed, "a")}, []Attempt{on(attemptFailed, "a")}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := NoteAttempts(Job{Attempts: slices.Clone(tc.history), Tried: 7}, tc.step, now)
			if want := join(tc.history[tc.lost:], tc.added); !slices.Equal(got.Attempts, want) {
				t.Errorf("%+v, want %+v", got.Attempts[max(0, len(got.Attempts)-3):], want[max(0, len(want)-3):])
			}
		})
	}
	t.Run("full, what is lost first", func(t *testing.T) {
		history := join([]Attempt{on(attemptFailed, "a"), {ReleaseID: "x", Outcome: attemptHeld, Until: ms(until)}, {ReleaseID: "y", Outcome: attemptHeld, Until: ms(now)}}, fill(253, "not-held"))
		j := NoteAttempts(Job{Attempts: history}, []Attempt{held(until)}, now)
		if len(j.Attempts) != 256 || !slices.Equal(j.Attempts[:3], history[:3]) || j.Attempts[3] != history[4] {
			t.Errorf("%+v", j.Attempts[:5])
		}
	})
}

// TestHistoryOnlyGrows: a stored history loses only what a full one may lose,
// and the title's history tells nothing twice for it.
func TestHistoryOnlyGrows(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	now := clock.db
	seen := Attempt{ReleaseID: "seen", Outcome: "not-held"}
	refused := Attempt{ReleaseID: "r", Outcome: "refused", Content: hashA}
	failed := Attempt{ReleaseID: "f", Outcome: attemptFailed, Content: hashA, Account: "a"}
	runs, over := HeldNote("h", hashA, now.Add(time.Hour)), HeldNote("o", hashA, now)
	added := Attempt{ReleaseID: "new", Outcome: "refused"}
	all := []Attempt{seen, refused, failed, runs, over}
	without := func(a Attempt) []Attempt {
		return append(slices.DeleteFunc(slices.Clone(all), func(o Attempt) bool { return o == a }), added)
	}
	for i, tc := range []struct {
		name string
		next []Attempt
		ok   bool
	}{
		{"one more", append(slices.Clone(all), added), true},
		{"without what a search saw", without(seen), true},
		{"without a hold that is over", without(over), true},
		{"without a refusal", without(refused), false},
		{"without a note with an account", without(failed), false},
		{"without a hold that runs", without(runs), false},
		{"in another order", []Attempt{refused, seen, runs, failed, over}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := runningJob(t, s, clock, int64(i+1))
			j.Attempts = all
			j = must(s.UpdateJob(ctx, j))
			next := j
			next.Attempts = tc.next
			_, err := s.UpdateJob(ctx, next)
			if tc.ok != (err == nil) || !tc.ok && !errors.Is(err, ErrStale) {
				t.Fatal(err)
			}
			if !tc.ok {
				return
			}
			check(t, s.tx(ctx, func(tx *sql.Tx) error { return s.WithTx(tx).RecordStep(ctx, j, next, nil, now) }))
			n := 0
			for _, e := range must(s.readTitleEvents(ctx, j.TitleKey, true)) {
				if e.Event == EventAddEnded {
					n++
				}
			}
			if n != 1 {
				t.Errorf("%d events for one refusal", n)
			}
		})
	}
}
