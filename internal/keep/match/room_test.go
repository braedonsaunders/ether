package match

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// household has several accounts, each of which answers an add as it is said to.
type household struct {
	*testing.T
	s      *Sources
	order  []string
	noAdds map[string]bool
	answer map[string]func() (sent bool, err error)
	asked  []string // the accounts, in the order in which they were asked
	sent   []string // those an add was sent to
	now    time.Time
	left   map[string]bool                         // that nobody waits for: they cannot be read
	items  map[string]map[string][]debrid.KeepItem // what is there, by account and torrent
}

func newHousehold(t *testing.T, s *Sources, accounts ...string) *household {
	h := &household{T: t, s: s, order: accounts, noAdds: map[string]bool{}, answer: map[string]func() (bool, error){}, now: executionTime}
	s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return h.now, nil })
	one := s.Inventories(t.Context())[0]
	s.Inventories = func(context.Context) (out []debrid.KeepInventory) {
		for _, id := range h.order {
			a := one
			a.ProviderID, a.Fingerprint, a.CredentialFP, a.Items, a.NoAdds = id, id+" user", id+" cred", h.items[id], h.noAdds[id]
			if h.left[id] {
				a.Left, a.Err = true, debrid.ErrAuth
			}
			a.Refresh = func(context.Context) debrid.KeepInventory { return a }
			out = append(out, a)
		}
		return out
	}
	s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		h.asked = append(h.asked, id)
		sent, err := true, error(nil)
		if say := h.answer[id]; say != nil {
			sent, err = say()
		}
		if !sent {
			return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, err
		}
		claim := fmt.Sprintf("claim %d", len(h.asked))
		check(t, q.Authorize(ctx, debrid.KeepDispatch{ProviderID: id, CredentialFP: id + " cred", InfoHash: q.Release.InfoHash, Purpose: q.Purpose, ClaimID: claim, CachedOnly: !q.Download}))
		h.sent = append(h.sent, id)
		switch {
		case err != nil && debrid.KeepNoOf(err) == debrid.KeepNoUncached: // it made an item to find that out
			return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepFailed, ItemID: "item " + claim, ClaimID: claim}, err
		case err != nil:
			return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected, ClaimID: claim}, err
		}
		return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepPending, ItemID: "item " + claim, ClaimID: claim, Origin: "created", Proof: "strong"}, nil
	}
	return h
}

func says(sent bool, err error) func() (bool, error) {
	return func() (bool, error) { return sent, err }
}

func until(at time.Time, why error) error { return &core.SourceCooldownError{Until: at, Cause: why} }

// known has the household know that the account is full until then.
func (h *household) known(id string, until time.Time) {
	h.Helper()
	must(dbOf(h.s.Store).ExecContext(h.Context(), `INSERT INTO keep_account_full(credential_fp,until) VALUES(?,?)`, id+" cred", until.UnixMilli()))
}

// took reports that j's add is on its way at the account.
func (h *household) took(j keep.Job, id string) {
	h.Helper()
	open := must(h.s.Store.TitleDispatches(h.Context(), j.KeepID, j.TitleKey))
	if j.Outcome != keep.JobDownloading || len(open) != 1 || open[0].ProviderID != id {
		h.Errorf("not on its way at %s: %+v, open %+v", id, j, open)
	}
}

// anew makes j as it was before its first step.
func (h *household) anew(j keep.Job) keep.Job {
	h.Helper()
	db := dbOf(h.s.Store)
	for _, table := range []string{"keep_account_full", "keep_dispatches", "keep_exclusions"} {
		must(db.ExecContext(h.Context(), `DELETE FROM `+table))
	}
	must(db.ExecContext(h.Context(), `UPDATE keep_jobs SET status='queued',outcome='',reason=?,adds=0,attempts='[]',resume_release=?,wait_provider_id='',wait_account_fp='',flag_at=NULL,selection_stop='',retry_at=0,wait_until=0,waiting_since=0,due_at=0,park='' WHERE id=?`, j.Reason, j.ResumeRelease, j.ID))
	return must(h.s.Store.Job(h.Context(), j.ID))
}

// Which account is next. Every row of three accounts, each in one of these states:
// known to be full, known to have room in the time that a title waits for it,
// paused, one that refuses the release before a send, one that says no to an add
// that was sent, one that takes no adds, and one with room. The rule, in the
// owner's order: one that takes no adds or is full is passed over; one that has
// room soon, or is paused, is waited for; one that refuses is passed over for this
// release; one that is sent to has the last word in this step. A full one that was
// not asked keeps the release from being spent, whoever said no: a sent no leaves
// the torrent out on that account alone, any other is not written down. A title
// that waits for room names the first full account and has one time.
func TestWhichAccountNext(t *testing.T) {
	names := []string{"one", "two", "three"}
	const (
		room = iota
		full
		soon
		paused
		refuses
		sentNo
		off
		states
	)
	words := []string{"room", "full", "soon", "paused", "refuses", "says no", "off"}
	noes := []error{core.ErrNotCached, debrid.ErrAddRefused, debrid.ErrBlockedHash}
	moment := executionTime.Add(10 * time.Minute)
	base, first := execution(t)
	base.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return rankedRows(1), nil }
	for n := range 2 * states * states * states {
		state, pick := []int{n % states, n / states % states, n / states / states % states}, n >= states*states*states
		no := noes[n%len(noes)]
		t.Run(fmt.Sprintf("%s,%s,%s pick %t %v", words[state[0]], words[state[1]], words[state[2]], pick, debrid.KeepNoOf(no)), func(t *testing.T) {
			s, j := base, first
			if j.Reason, j.ResumeRelease = "", ""; pick {
				j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
			}
			h := newHousehold(t, &s, names...)
			j = h.anew(j)
			var ends []time.Time
			named, takers := "", 0
			for i, id := range names {
				switch state[i] {
				case full:
					ends = append(ends, executionTime.Add(time.Duration(5-i)*time.Hour)) // the later ones have room first
				case soon:
					ends = append(ends, executionTime.Add(waitedFor-time.Duration(i)*time.Minute))
				case paused:
					h.answer[id] = says(false, until(moment, core.ErrDownloadPaused))
				case refuses:
					h.answer[id] = says(false, core.ErrNotCached)
				case sentNo:
					h.answer[id] = says(true, no)
				case off:
					h.noAdds[id], h.answer[id] = true, says(false, debrid.ErrKeepAddsOff)
				}
				if state[i] != off {
					takers++
				}
				if state[i] == full || state[i] == soon {
					if h.known(id, ends[len(ends)-1]); named == "" {
						named = id
					}
				}
			}
			var asked, sent []string
			at, waits, end := time.Time{}, "", "" // what the title waits for, and how the walk ended
			if len(ends) > 0 {
				at = slices.MinFunc(ends, time.Time.Compare)
				waits = named
			}
			if len(ends) == 0 || len(ends) < takers {
				ended, no, before := len(ends) == 0, false, ""
				for i, id := range names {
					if end != "" {
						break
					}
					switch state[i] {
					case off:
						asked = append(asked, id)
					case full:
						before = names[slices.IndexFunc(state, func(s int) bool { return s == full || s == soon })]
					case soon:
						at, end = executionTime.Add(waitedFor-time.Duration(i)*time.Minute), "waits"
					case paused:
						asked, at, end = append(asked, id), moment, "waits"
						if waits = before; before == "" {
							waits = id
						}
					case refuses:
						asked, no = append(asked, id), true
					case sentNo:
						asked, sent = append(asked, id), append(sent, id)
						if end = "no"; ended {
							end = "spent"
						}
					case room:
						asked, sent, end = append(asked, id), append(sent, id), "added"
					}
				}
				if end == "" && ended {
					if end = "off"; no {
						end = "spent"
					}
				}
			}
			j, _ = turn(t, s, j)
			if !slices.Equal(h.asked, asked) || !slices.Equal(h.sent, sent) {
				t.Fatalf("asked %v, sent %v; want %v, %v", h.asked, h.sent, asked, sent)
			}
			spent := keep.Spent(j.Attempts, "r000", rankedHash(0))
			out := must(s.Store.Exclusions(t.Context(), keep.Job{}, []string{"one user", "two user", "three user"}, []string{rankedHash(0)}, h.now))
			now := !j.WaitUntil.After(h.now) && !j.RetryAt.After(h.now)
			ok := spent == (end == "spent") && j.Adds == len(sent)
			switch end {
			case "added":
				ok = ok && j.Outcome == keep.JobDownloading && len(out) == 0
			case "no":
				x, there := out[keep.OpenContent{ContentKey: rankedHash(0), AccountFP: sent[0] + " user"}]
				kept := keep.HeldFor
				if debrid.KeepNoOf(no) == debrid.KeepNoBlocked {
					kept = keep.ExcludedFor
				}
				ok = ok && now && j.Status == keep.JobParked && there && len(out) == 1 && x.Until.Equal(h.now.Add(kept)) && j.WaitAccountFP == named+" user"
			case "spent":
				ok = ok && len(out) == 0 && (pick && j.Status == keep.JobFailed || !pick && now)
			case "off":
				ok = ok && j.Outcome == keep.JobAddsOff
			default: // it waits
				ok = ok && j.Status == keep.JobParked && j.Outcome == keep.JobWaiting && j.WaitUntil.Equal(at) && j.WaitAccountFP == waits+" user" && j.Found && len(out) == 0 && keep.HeldUntil(j.Attempts, "r000", rankedHash(0), h.now).IsZero()
			}
			if !ok {
				t.Errorf("want %q at %s for %q; spent %t, out %v: %+v", end, at, waits, spent, out, j)
			}
		})
	}
}

// The first account refuses an add for want of room: the second has it at once,
// for a film, an episode, a season's episode and a pick. The refused add counts as
// none, and another leader goes on from there as well.
func TestFullAccountGoesOn(t *testing.T) {
	for _, kind := range []string{"film", "episode", "season", "pick"} {
		t.Run(kind, func(t *testing.T) {
			var s Sources
			var j keep.Job
			want := rankedHash(0)
			switch kind {
			case "film":
				s, j, _ = cinemaFilm(t, keep.JobAdd)
				film := filmIn(executionTime.Add(-90*day), executionTime.Add(-30*day))
				s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return &film, nil }
				s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return filmRows()[1:], nil }
				want = rankedHash(1)
			case "season":
				w := newSeasonShow(t, 6, 6)
				s, j, want = w.Sources, w.give(4, rankedHash(3)), rankedHash(3)
			default:
				s, j = execution(t)
			}
			if kind == "pick" {
				j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
				j = must(s.Store.UpdateJob(t.Context(), j))
			}
			h := newHousehold(t, &s, "one", "two")
			h.answer["one"] = says(true, core.ErrDownloadLimit)
			j, r := turn(t, s, j)
			if j.Status != keep.JobParked || j.WaitUntil.After(h.now) || j.RetryAt.After(h.now) || j.Adds != 0 || j.Sent() || keep.Spent(j.Attempts, r.Found, want) || j.WaitAccountFP != "one user" {
				t.Fatalf("refused: %+v", j)
			}
			check(t, dbErr(dbOf(s.Store).ExecContext(t.Context(), `INSERT INTO cluster_leader(id,node_id,epoch,acquired_at) VALUES(1,'node',2,0)`)))
			s.Store = s.Store.AsLeader("node", 2)
			j, _ = turn(t, s, j)
			h.took(j, "two")
			if !slices.Equal(h.sent, []string{"one", "two"}) || j.Adds != 1 || j.WaitAccountFP != "" {
				t.Errorf("sent %v, %+v", h.sent, j)
			}
			if open := must(s.Store.TitleDispatches(t.Context(), j.KeepID, j.TitleKey)); len(open) != 1 || open[0].ContentKey != want {
				t.Errorf("open %+v", open)
			}
		})
	}
}

// If every account is full the season's job is over: that is about the
// household, and the release is as good as before.
func TestSeasonJobWithoutRoom(t *testing.T) {
	w := newSeasonShow(t, 6, 6)
	j := w.give(4, rankedHash(3))
	h := newHousehold(t, &w.Sources, "one", "two")
	h.answer["one"], h.answer["two"] = says(true, core.ErrDownloadLimit), says(true, until(executionTime.Add(48*time.Hour), core.ErrDownloadLimit))
	j = follow(t, w.Sources, j)
	if end, until := j.SeasonEnd(); end != keep.EndNoRoom || !until.Equal(executionTime.Add(fullFor)) || j.Status != keep.JobFailed || !slices.Equal(h.sent, []string{"one", "two"}) {
		t.Errorf("about %q until %s, sent %v, %+v", end, until, h.sent, j)
	}
	j = follow(t, w.Sources, w.give(5, rankedHash(3)))
	if end, _ := j.SeasonEnd(); end != keep.EndNoRoom || len(h.sent) != 2 || j.Sent() {
		t.Errorf("the next: %q, sent %v", end, h.sent)
	}
}

// Many titles and a full first account: one add in six hours is refused there,
// whoever leads, and the rest go to the second at once. When both are full, both
// get one in six hours, every title waits for the first and names it, however the
// two times alternate, and each is warned of a day after it began to wait. Once
// the first has room it is the first again.
func TestManyTitlesOneRefusal(t *testing.T) {
	s, first := execution(t)
	h := newHousehold(t, &s, "one", "two")
	jobs := siblings(t, &s, first, 30)
	search := s.Search
	s.Search = func(ctx context.Context, title *core.Title, q string) ([]core.Release, error) {
		rows, err := search(ctx, title, q)
		for i := range rows { // each has a release of its own
			rows[i].InfoHash = fmt.Sprintf("%040x", title.Episode*100+i+1)
		}
		return rows, err
	}
	count := func(id string) (n int) {
		for _, to := range h.sent {
			if to == id {
				n++
			}
		}
		return n
	}
	limit := says(true, core.ErrDownloadLimit)
	h.answer["one"] = limit
	for i := range 10 {
		jobs[i] = follow(t, s, jobs[i])
		h.took(jobs[i], "two")
	}
	if count("one") != 1 || count("two") != 10 {
		t.Fatalf("sent %v", h.sent)
	}
	h.now, h.sent = h.now.Add(2*time.Hour), nil
	h.answer["two"] = limit
	left := jobs[10:]
	start := h.now
	for h.now.Before(start.Add(24 * time.Hour)) {
		next := start.Add(48 * time.Hour)
		for i := range left {
			if !left[i].WaitUntil.After(h.now) {
				left[i] = follow(t, s, left[i])
			}
			if left[i].WaitAccountFP != "one user" || left[i].Status != keep.JobParked || !left[i].FlagAt.Equal(start.Add(24*time.Hour)) {
				t.Fatalf("at %s: %+v", h.now.Sub(start), left[i])
			}
			if left[i].WaitUntil.Before(next) {
				next = left[i].WaitUntil
			}
		}
		h.now = next
	}
	if n, m := count("one"), count("two"); n != 4 || m != 4 {
		t.Errorf("in a day %d and %d refused adds", n, m)
	}
	for i := range left {
		if left[i] = follow(t, s, left[i]); left[i].Outcome != keep.JobWaitedTooLong || left[i].Adds != 0 {
			t.Errorf("after a day: %+v", left[i])
		}
	}
	h.now, h.sent = h.now.Add(fullFor), nil
	h.answer = map[string]func() (bool, error){}
	for _, j := range left {
		if j = follow(t, s, j); j.Adds != 1 {
			t.Errorf("counted: %+v", j)
		}
		h.took(j, "one")
	}
}

// Twelve releases that the second account says no to while the first is full.
// Before a send that is not written down, and the title has one time for all: when
// the first has room. A no to an add that was sent counts, and the tenth ends
// nothing: the title waits for the first account too, and its count begins anew.
// The warning's time stays, and then the first gets the best release.
func TestAllRefusedBesideFullAccount(t *testing.T) {
	for _, sent := range []bool{false, true} {
		for _, named := range []time.Duration{fullFor, 48 * time.Hour} {
			t.Run(fmt.Sprintf("sent %t, room in %s", sent, named), func(t *testing.T) {
				s, j := execution(t)
				s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return rankedRows(12), nil }
				h := newHousehold(t, &s, "one", "two")
				h.answer["one"], h.answer["two"] = says(true, until(h.now.Add(named), core.ErrDownloadLimit)), says(sent, core.ErrNotCached)
				j = follow(t, s, j)
				adds := 0
				if sent {
					adds = keep.MaxAdds
				}
				if len(h.sent) != 1+adds || j.Status != keep.JobParked || j.Outcome != keep.JobWaiting || j.WaitAccountFP != "one user" || !j.WaitUntil.Equal(executionTime.Add(named)) || !j.Found || j.Adds != 0 || !j.FlagAt.Equal(executionTime.Add(24*time.Hour)) {
					t.Fatalf("sent %v, %+v", h.sent, j)
				}
				h.now = j.WaitUntil
				h.answer["one"], h.sent = nil, nil
				j = follow(t, s, j)
				if h.took(j, "one"); j.Adds != 1 || must(s.Store.TitleDispatches(t.Context(), j.KeepID, j.TitleKey))[0].ReleaseID != "r000" {
					t.Errorf("sent %v, %+v", h.sent, j)
				}
			})
		}
	}
}

// Beside a full account an add counts for good if the release was of no use, and not
// if the account said no to it: ten of the first end the job, in one round or several.
func TestTenOfNoUseBesideFullAccount(t *testing.T) {
	for _, ofUse := range []int{0, 1, 6} { // of the first ten
		t.Run(fmt.Sprint(ofUse), func(t *testing.T) {
			s, j := execution(t)
			s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return rankedRows(30), nil }
			h := newHousehold(t, &s, "one", "two")
			h.known("one", h.now.Add(1000*time.Hour))
			h.answer["two"] = func() (bool, error) {
				if len(h.sent) < ofUse {
					return true, debrid.ErrAddRefused
				}
				return true, core.ErrWrongContent
			}
			if ofUse > 0 {
				j = follow(t, s, j)
				if j.Status != keep.JobParked || j.Outcome != keep.JobWaiting || len(h.sent) != keep.MaxAdds || j.Adds != keep.MaxAdds-ofUse {
					t.Fatalf("sent %v, %+v", h.sent, j)
				}
				must(dbOf(s.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET wait_until=0,retry_at=0,due_at=0 WHERE id=?`, j.ID))
				j = must(s.Store.Job(t.Context(), j.ID))
			}
			j = follow(t, s, j)
			if j.Status != keep.JobFailed || j.Outcome != keep.JobExhausted || j.Adds != keep.MaxAdds || len(h.sent) != keep.MaxAdds+ofUse {
				t.Errorf("sent %d, %+v", len(h.sent), j)
			}
		})
	}
}

// Without a full account the tenth add in vain ends the job, as before.
func TestTenAddsWithoutFullAccount(t *testing.T) {
	s, j := execution(t)
	s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return rankedRows(12), nil }
	h := newHousehold(t, &s, "one")
	h.answer["one"] = says(true, core.ErrNotCached)
	if j = follow(t, s, j); j.Status != keep.JobFailed || j.Outcome != keep.JobExhausted || j.Adds != keep.MaxAdds {
		t.Errorf("%+v", j)
	}
}

// The owner adds a third account while the first is full and the second takes
// nothing: it gets the best release at once.
func TestThirdAccountAdded(t *testing.T) {
	for _, sent := range []bool{false, true} {
		s, j := execution(t)
		h := newHousehold(t, &s, "one", "two")
		h.answer["one"], h.answer["two"] = says(true, core.ErrDownloadLimit), says(sent, core.ErrNotCached)
		j = follow(t, s, j)
		h.order = append(h.order, "three")
		if n, err := s.Store.AccountsEdited(t.Context()); err != nil || n != 1 {
			t.Fatalf("woke %d, %v", n, err)
		}
		j = follow(t, s, must(s.Store.Job(t.Context(), j.ID)))
		// The full one is asked anew first.
		h.took(j, "three")
		if open := must(s.Store.TitleDispatches(t.Context(), j.KeepID, j.TitleKey)); len(open) != 1 || open[0].ReleaseID != "r000" {
			t.Errorf("sent %t: %v, open %+v", sent, h.sent, open)
		}
	}
}

// The tenth no beside a full account has the title wait from there on, so room that
// comes at once finds it with adds left.
func TestRoomRightAfterTheTenthNo(t *testing.T) {
	s, j := execution(t)
	s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return rankedRows(12), nil }
	h := newHousehold(t, &s, "one", "two")
	h.known("one", h.now.Add(fullFor))
	h.answer["two"] = says(true, debrid.ErrAddRefused)
	for len(h.sent) < keep.MaxAdds {
		j, _ = turn(t, s, j)
	}
	if j.Status != keep.JobParked || j.Adds != 0 || j.WaitAccountFP != "one user" || !j.WaitUntil.Equal(h.now.Add(fullFor)) {
		t.Fatalf("%+v", j)
	}
	must(s.Store.AccountsEdited(t.Context()))
	j, _ = turn(t, s, must(s.Store.Job(t.Context(), j.ID)))
	h.took(j, "one")
}

// An add that nobody knows the end of keeps its torrent from every other account,
// also when its own is full by now, and the title waits for that. If its account
// cannot be read, or is not there any more, another release goes, but for a pick.
// One that is stopped at its file selection holds nothing up. That is about this
// add: its title can have been stopped with another one before.
func TestOpenAddGoesFirst(t *testing.T) {
	const unanswered, stoppedBefore, stopped = "", "before", "now"
	for _, tc := range []struct {
		name       string
		add        string
		left, gone bool
		pick       bool
		want       string // the release that goes to the second account
	}{
		{"full", unanswered, false, false, false, ""},
		{"stopped before", stoppedBefore, false, false, false, ""},
		{"not readable", unanswered, true, false, false, "r001"},
		{"gone", unanswered, false, true, false, "r001"},
		{"not readable, a pick", unanswered, true, false, true, ""},
		{"stopped", stopped, false, false, false, "r000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, first := execution(t)
			jobs := siblings(t, &s, first, 2)
			h := newHousehold(t, &s, "one", "two")
			lead, _ := turn(t, s, jobs[0])
			h.took(lead, "one")
			if tc.add != unanswered {
				must(dbOf(s.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET selection_stop=? WHERE id=?`, keep.StopBlocked, lead.ID))
			}
			if tc.add != stopped {
				must(dbOf(s.Store).ExecContext(t.Context(), `UPDATE keep_dispatches SET state=?,item_id=''`, keep.DispatchAuthorized))
			}
			h.known("one", h.now.Add(fullFor))
			h.asked, h.left = nil, map[string]bool{"one": tc.left}
			if tc.gone {
				h.order = []string{"two"}
			}
			j := jobs[1]
			if tc.pick {
				title := must(s.Title(t.Context(), j.TitleKey))
				j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(must(s.Search(t.Context(), title, ""))[0]).encode()
				j = must(s.Store.UpdateJob(t.Context(), j))
			}
			j, _ = turn(t, s, j)
			if tc.want == "" {
				if len(h.asked) != 0 || j.Status != keep.JobParked || j.Outcome != keep.JobWaiting || !j.WaitUntil.After(h.now) {
					t.Errorf("asked %v, %+v", h.asked, j)
				}
				return
			}
			h.took(j, "two")
			if open := must(s.Store.TitleDispatches(t.Context(), j.KeepID, j.TitleKey)); len(open) != 1 || open[0].ReleaseID != tc.want {
				t.Errorf("open %+v", open)
			}
		})
	}
}

func onItsWay(account, hash string) map[string]map[string][]debrid.KeepItem {
	return map[string]map[string][]debrid.KeepItem{account: {hash: {{ID: "77", State: debrid.ObservedTransfer}}}}
}

// What an account said while a full one was not asked holds for other titles, but
// not for a pick, and "not cached" not for an add that may download. It is about
// an add: a title follows what is on its way there all the same.
func TestNoOnOneAccount(t *testing.T) {
	for _, tc := range []struct {
		name           string
		no             error
		download, pick bool
		goes           bool
		there          bool // somebody has begun it there meanwhile
	}{
		{"not cached", core.ErrNotCached, false, false, false, false},
		{"not cached, downloads on", core.ErrNotCached, true, false, true, false},
		{"declined", debrid.ErrAddRefused, true, false, false, false},
		{"declined, a pick", debrid.ErrAddRefused, false, true, true, false},
		{"not cached, on its way", core.ErrNotCached, false, false, false, true},
		{"declined, on its way", debrid.ErrAddRefused, false, false, false, true},
		{"declined, on its way, a pick", debrid.ErrAddRefused, false, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, first := execution(t)
			jobs := siblings(t, &s, first, 2)
			search := s.Search
			s.Search = func(ctx context.Context, title *core.Title, q string) ([]core.Release, error) {
				rows, err := search(ctx, title, q)
				return rows[:1], err
			}
			h := newHousehold(t, &s, "one", "two")
			h.known("one", h.now.Add(fullFor))
			h.answer["two"] = says(true, tc.no)
			turn(t, s, jobs[0])
			h.answer["two"], h.sent = nil, nil
			s.Download = func() bool { return tc.download }
			j := jobs[1]
			if tc.pick {
				title := must(s.Title(t.Context(), j.TitleKey))
				j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(must(s.Search(t.Context(), title, ""))[0]).encode()
				j = must(s.Store.UpdateJob(t.Context(), j))
			}
			if tc.there {
				h.items = onItsWay("two", rankedHash(0))
			}
			if j, _ = turn(t, s, j); tc.goes {
				h.took(j, "two")
			} else if tc.there {
				if len(h.sent) != 0 || j.Outcome != keep.JobDownloading {
					t.Errorf("sent %v, %+v", h.sent, j)
				}
			} else if len(h.sent) != 0 || j.WaitAccountFP != "one user" {
				t.Errorf("sent %v, %+v", h.sent, j)
			}
		})
	}
}

// A pick goes to the next account too, and never to another release: refused
// there it waits for the first, or follows what comes on its way there.
func TestPickBesideFullAccount(t *testing.T) {
	s, j := execution(t)
	j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(2)[1]).encode()
	j = must(s.Store.UpdateJob(t.Context(), j))
	h := newHousehold(t, &s, "one", "two")
	h.known("one", executionTime.Add(time.Hour))
	h.answer["two"] = says(true, core.ErrNotCached)
	j = follow(t, s, j)
	if j.Status != keep.JobParked || j.Reason != keep.ReasonPicked || !j.WaitUntil.Equal(executionTime.Add(time.Hour)) || j.WaitAccountFP != "one user" || !j.Found || !slices.Equal(h.asked, []string{"two"}) {
		t.Fatalf("asked %v, %+v", h.asked, j)
	}
	h.items = onItsWay("two", rankedHash(1))
	check(t, dbErr(dbOf(s.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET wait_until=0,retry_at=0,due_at=0 WHERE id=?`, j.ID)))
	if j, _ = turn(t, s, must(s.Store.Job(t.Context(), j.ID))); j.Outcome != keep.JobDownloading || len(h.sent) != 1 {
		t.Fatalf("on its way at two: sent %v, %+v", h.sent, j)
	}
	h.now, h.items = h.now.Add(time.Hour), nil
	j, _ = turn(t, s, j)
	h.took(j, "one")
}

// The end of a season's search beside a full account: the second one takes none of
// twelve packs. None of that is a try of the season's, so nothing rests for a week,
// and once the first has room it gets the best of them.
func TestSeasonBesideFullAccount(t *testing.T) {
	for _, sent := range []bool{false, true} {
		w := newTurning(t, 6, 6)
		h := newHousehold(t, &w.Sources, "one", "two")
		w.seasons.Takers = func() []string { return []string{"one cred", "two cred"} }
		w.found = func(ep int) (rows []core.Release, steps []int) {
			for i := range 12 {
				r := packFor(ep, rankedHash(i))
				r.ID, r.Info.FullSeason, r.Info.Seasons = fmt.Sprint("pack", i), true, []int{1}
				rows, steps = append(rows, r), append(steps, 12-i)
			}
			return rows, steps
		}
		h.answer["one"], h.answer["two"] = says(true, core.ErrDownloadLimit), says(sent, core.ErrNotCached)
		wait := w.turns()
		if n := len(h.sent); wait != fullFor || !sent && n != 1 || sent && n != 13 {
			t.Fatalf("sent %t: waits %s, sent %v", sent, wait, h.sent)
		}
		h.now, h.answer["one"], h.sent = h.now.Add(fullFor), nil, nil
		if w.turns(); !slices.Equal(h.sent, []string{"one"}) {
			t.Errorf("then sent %v", h.sent)
		}
	}
}

// What is known of an account ends with its credential, and an edit of the
// accounts has everybody look again. A new leader knows it as the last one did.
func TestFullAccountIsForgotten(t *testing.T) {
	s, j := execution(t)
	h := newHousehold(t, &s, "one")
	h.answer["one"] = says(true, core.ErrDownloadLimit)
	if j = follow(t, s, j); len(h.sent) != 1 || !j.WaitUntil.Equal(executionTime.Add(fullFor)) {
		t.Fatalf("sent %v, %+v", h.sent, j)
	}
	flag := j.FlagAt
	full := func(credential string) int {
		return len(must(s.Store.FullAccounts(t.Context(), []string{credential}, h.now)))
	}
	if full("one cred") != 1 || full("another") != 0 {
		t.Fatal("not known by its credential")
	}
	check(t, dbErr(dbOf(s.Store).ExecContext(t.Context(), `INSERT INTO cluster_leader(id,node_id,epoch,acquired_at) VALUES(1,'node',2,0)`)))
	if _, err := s.Store.AsLeader("node", 1).AccountsEdited(t.Context()); !errors.Is(err, keep.ErrNotLeader) || full("one cred") != 1 {
		t.Fatalf("a former leader: %v", err)
	}
	if n, err := s.Store.AsLeader("node", 2).AccountsEdited(t.Context()); err != nil || n != 1 || full("one cred") != 0 {
		t.Fatalf("woke %d, %v", n, err)
	}
	if j = must(s.Store.Job(t.Context(), j.ID)); j.WaitUntil.After(h.now) || !j.FlagAt.Equal(flag) || len(must(s.Store.DueJobs(t.Context(), 9))) != 1 {
		t.Errorf("%+v", j)
	}
}

func dbErr(_ sql.Result, err error) error { return err }

// turn runs one step of j and stores it as the runner does.
func turn(t *testing.T, s Sources, j keep.Job) (keep.Job, runner.Result) {
	t.Helper()
	ctx := t.Context()
	j = leaseJob(t, s, j)
	r := s.NewPass().Run(ctx, j)
	if r.Release != nil {
		defer r.Release()
	}
	if r.Settle != nil {
		must(s.Store.SettleDispatch(ctx, keep.Settler{Node: j.OwnerNode, Owner: j}, *r.Settle, runner.Continuation(r)))
		return must(s.Store.Job(ctx, j.ID)), r
	}
	return must(s.Store.Advance(ctx, j, j.OwnerNode, 0, func(tx *keep.Store, j keep.Job, now time.Time, _ bool) (keep.Job, error) {
		next, err := runner.Continuation(r)(j, keep.Settled{Current: true, Decision: keep.DispatchDecision{Action: keep.DispatchRelease}}, now)
		if err == nil {
			err = tx.RecordStep(ctx, j, next, r.Search, now)
		}
		if err == nil && r.Publish != nil {
			err = r.Publish(ctx, tx, j)
		}
		return next, err
	})), r
}

// follow takes turns until j ends or waits.
func follow(t *testing.T, s Sources, j keep.Job) keep.Job {
	t.Helper()
	for range 40 {
		j, _ = turn(t, s, j)
		if now := must(s.Store.DatabaseTime(t.Context())); j.Status != keep.JobParked || j.WaitUntil.After(now) || j.RetryAt.After(now) {
			return j
		}
	}
	t.Fatalf("no end: %+v", j)
	return j
}

// The season's turn with real jobs: the pack goes to the second account when the
// first is full, with one search. When both are, one job finds it out for the
// household, and no other is made until the first of them has room.
func TestSeasonTurnFullAccounts(t *testing.T) {
	for _, both := range []bool{false, true} {
		w := newTurning(t, 6, 6)
		h := newHousehold(t, &w.Sources, "one", "two")
		w.seasons.Takers = func() []string { return []string{"one cred", "two cred"} }
		limit := says(true, core.ErrDownloadLimit)
		if h.answer["one"] = limit; both {
			h.answer["two"] = limit
		}
		wait := w.turns()
		if !slices.Equal(h.sent, []string{"one", "two"}) || w.searches != 1 {
			t.Fatalf("both %t: sent %v, %d searches", both, h.sent, w.searches)
		}
		if !both {
			continue
		}
		if wait != fullFor {
			t.Errorf("waits %s", wait)
		}
		h.now, h.answer["one"] = h.now.Add(fullFor), nil
		w.turns()
		if !slices.Equal(h.sent, []string{"one", "two", "one"}) || w.searches != 1 {
			t.Errorf("then sent %v, %d searches", h.sent, w.searches)
		}
	}
}

// bound is the release the title of j is bound to.
func bound(t *testing.T, s Sources, j keep.Job) string {
	t.Helper()
	return must(s.Store.Bindings(t.Context(), j.KeepID))[0].ReleaseID
}
