package match

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// orders are the six orders of three accounts.
var orders = [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}

// kinds are the ways to stand of TestOrderOfTheAccounts.
func kinds(t *testing.T) []standing {
	has := heldError(t)
	keeps := func(h *household, id string, end time.Time) {
		must(dbOf(h.s.Store).ExecContext(h.Context(), `INSERT INTO keep_exclusions(account_fp,content_key,reason,until) VALUES(?,?,'declined',?)`, id+" user", rankedHash(0), end.UnixMilli()))
	}
	paused := func(h *household, id string, end time.Time) {
		h.answer[id] = says(false, until(end, core.ErrDownloadPaused))
	}
	// Another title's add of the torrent there is stopped at the file selection.
	stopped := func(h *household, id string, _ time.Time) {
		h.Helper()
		db := dbOf(h.s.Store)
		var other int64
		if err := db.QueryRowContext(h.Context(), `SELECT id FROM keep_jobs WHERE selection_stop='other'`).Scan(&other); err != nil {
			k := must(h.s.Store.Add(h.Context(), keep.Keep{TitleKey: core.EpisodeKey(2, 1, 3), Profile: "HD"}, keep.Reason{Reason: "owner"}))
			other = must(h.s.Store.AddJob(h.Context(), keep.Job{KeepID: k.ID, Kind: keep.JobAdd})).ID
			must(db.ExecContext(h.Context(), `UPDATE keep_jobs SET selection_stop='other',status='waiting',wait_until=? WHERE id=?`, keep.Passive.UnixMilli(), other))
		}
		must(db.ExecContext(h.Context(), `INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,selection,release_id,release_name,release_size,private,target,purpose,cached_only,backup,job_id,keep_id,title_key,claim_id,install_id,node,epoch,state,charged,item_kind,item_id,queue_id,selected,select_count,authorized_at,read_at,updated_at)
SELECT ?,?,'realdebrid',?,?,?,'','r','r',0,0,'','keep-new',0,0,j.id,j.keep_id,j.title_key,'c'||?,'local','node',0,'selecting',1,'','item','','[]',0,0,0,0 FROM keep_jobs j WHERE j.id=?`,
			"stopped "+id, id, id+" user", id+" cred", rankedHash(0), id, other))
	}
	unfinished := func(h *household, id string, _ time.Time) {
		keeps(h, id, h.now.Add(-time.Hour))
		must(dbOf(h.s.Store).ExecContext(h.Context(), `UPDATE keep_exclusions SET reason='stalled' WHERE account_fp=?`, id+" user"))
		if h.items == nil {
			h.items = map[string]map[string][]debrid.KeepItem{}
		}
		h.items[id] = map[string][]debrid.KeepItem{rankedHash(0): {{ID: "still", State: debrid.ObservedTransfer}}}
	}
	return []standing{
		{name: "stopped", set: stopped},
		{name: "unfinished", set: unfinished},
		{name: "has it before a send", set: func(h *household, id string, _ time.Time) { h.answer[id] = says(false, has) }},
		{name: "free", set: func(*household, string, time.Time) {}},
		{name: "says no", set: func(h *household, id string, _ time.Time) { h.stands(id, noOne) }},
		{name: "has it", set: func(h *household, id string, _ time.Time) { h.answer[id] = says(true, has) }},
		{name: "full", until: 2 * time.Hour, set: func(h *household, id string, end time.Time) { h.known(id, end); h.answer[id] = nil }},
		{name: "room soon", until: 10 * time.Minute, set: func(h *household, id string, end time.Time) { h.known(id, end); h.answer[id] = nil }},
		{name: "kept out", until: 3 * time.Hour, set: keeps},
		{name: "kept out for days", until: 60 * time.Hour, set: keeps},
		{name: "paused", until: 4 * time.Hour, set: paused},
		{name: "paused for days", until: 60 * time.Hour, set: paused},
		{name: "lapsed", set: func(h *household, id string, _ time.Time) { h.stands(id, lapsedOne) }},
		{name: "unread", set: func(h *household, id string, _ time.Time) { h.stands(id, unreadOne) }},
		{name: "refuses before a send", set: func(h *household, id string, _ time.Time) { h.answer[id] = says(false, core.ErrNotCached) }},
	}
}

// followed is what became of a job: when it was looked at, what was sent then, and how
// it ended. Which account it was is left out: that is what the order decides.
type followed struct {
	times []string
	sent  map[string]int // the releases, and how often each went out
	job   keep.Job
	taker string
}

// The order of the accounts says who is asked first, and nothing else. Once one of them
// has said no, every set of three gives the same in all six orders, however the others
// stand after that: the same times, the same number of adds, the same end. The two
// others change after the first no, as they do between two looks at a title.
//
// While nobody has said no there is one exception, as there has always been (whoseTurn): the
// first account that is free, paused or has room soon has its turn, and if it is not
// free the whole job waits for it. Those rows say what each order gives, so that a
// change of it is seen.
//
// Every seventh set is enough for fewer, counted over those that are run: there are far
// more than that of each way to stand.
func TestOrderOfTheAccounts(t *testing.T) {
	ids := []string{"one", "two", "three"}
	base, first := execution(t)
	base.Usenet = nil
	releases := 0
	base.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return rankedRows(releases), nil }
	run := func(t *testing.T, as []standing, order []int, pick, no bool, long time.Duration) followed {
		s, j := base, first
		if j.Reason, j.ResumeRelease = "", ""; pick {
			j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
		}
		h := newHousehold(t, &s, "one", "two", "three")
		h.order = []string{ids[order[0]], ids[order[1]], ids[order[2]]}
		j = h.anew(j)
		out := followed{sent: map[string]int{}}
		add := s.Add
		s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
			r, err := add(ctx, id, q)
			if r.Sent && !errors.Is(err, core.ErrDownloadLimit) {
				if out.sent[q.Release.ID]++; err == nil {
					out.taker = id
				}
			}
			return r, err
		}
		if no {
			h.stands("two", lapsedOne)
			h.stands("three", lapsedOne)
			as[0].set(h, "one", h.now)
			j, _ = turn(t, s, j)
			h.left = nil
			if j.Adds != 1 {
				t.Fatalf("nobody said no: %+v", j)
			}
		}
		start := h.now
		for i, a := range as {
			if i > 0 || !no {
				a.set(h, ids[i], start.Add(a.until))
			}
		}
		// When it may look again: at the end of what an account is, six hours after a
		// step, or a day after one that found nobody left. Only an account that cannot be
		// read is looked at as time allows.
		marks, polls, over := []time.Time{}, false, false
		for _, a := range as {
			marks, polls = append(marks, start.Add(a.until)), polls || a.name == "lapsed" || a.name == "unread"
		}
		for range 300 {
			marks = append(marks, h.now.Add(keep.HeldFor))
			for i, a := range as {
				if strings.HasPrefix(a.name, "paused") && !h.now.Before(start.Add(a.until)) {
					h.answer[ids[i]] = nil
				}
			}
			if j, _ = turn(t, s, j); j.Status != keep.JobParked || j.Outcome == keep.JobDownloading {
				over = true
				break
			}
			next := j.WaitUntil
			if j.RetryAt.After(next) {
				next = j.RetryAt
			}
			if next.After(h.now) {
				if j.Outcome == keep.JobExhausted {
					marks = append(marks, h.now.Add(24*time.Hour))
				}
				if next.Sub(h.now) > keep.ExcludedFor || !polls && !slices.ContainsFunc(marks, func(m time.Time) bool { return next.Sub(m).Abs() <= 5*time.Minute }) {
					t.Errorf("%v: at %s it waits for %s, and nothing ends then: %+v", order, h.now.Sub(start), next.Sub(start), j)
				}
				at := fmt.Sprintf("%s %s", next.Sub(start).Truncate(10*time.Minute), j.Outcome)
				if len(out.times) == 0 || out.times[len(out.times)-1] != at {
					out.times = append(out.times, at)
				}
				if over = next.Sub(start) > long; over {
					break
				}
				h.now = next.Add(time.Second)
			}
		}
		if out.job = j; !over && h.now.Sub(start) < long/2 {
			t.Errorf("%v: no end: %+v", order, j)
		}
		return out
	}
	all := kinds(t)
	of := func(a, b, c int) string { return all[a].name + ", " + all[b].name + ", " + all[c].name }
	n := 0
	for a := range all {
		for b := range all {
			for c := b; c < len(all); c++ {
				as := []standing{all[a], all[b], all[c]}
				no := as[0].name == "says no" || as[0].name == "has it"
				answers := slices.ContainsFunc(as, func(s standing) bool { return s.name == "says no" || s.name == "has it" })
				if !no && (answers || a > b) {
					continue
				}
				if n++; n%7 != 0 && fewer(base.Store) {
					continue
				}
				for _, pick := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s, pick %t", of(a, b, c), pick), func(t *testing.T) {
						if !no {
							releases = 1
							for _, order := range orders {
								got := run(t, as, order, pick, false, 0)
								said := fmt.Sprintf("%v, sent %v, %s", got.times, got.sent, got.job.Status)
								turn := slices.IndexFunc(order, func(i int) bool {
									// A pick passes what other jobs were told.
									return as[i].name == "free" || as[i].name == "room soon" || strings.HasPrefix(as[i].name, "paused") || pick && strings.HasPrefix(as[i].name, "kept out")
								})
								if turn < 0 { // nobody has a turn: the same in every order
									if want := run(t, as, orders[0], pick, false, 0); fmt.Sprintf("%v, sent %v, %s", want.times, want.sent, want.job.Status) != said {
										t.Errorf("%v: %s, else %v", order, said, want.times)
									}
									continue
								}
								x := as[order[turn]]
								want := fmt.Sprintf("[%s waiting], sent map[], waiting", x.until)
								if x.name == "free" || strings.HasPrefix(x.name, "kept out") {
									want = "[], sent map[r000:1], waiting"
								}
								if said != want {
									t.Errorf("%v: %s, want %s", order, said, want)
								}
							}
							return
						}
						releases = 3
						var want string
						for _, order := range orders {
							got := run(t, as, order, pick, true, 5*24*time.Hour)
							said := fmt.Sprintf("%v, taken %t, %s %s", got.times, got.taker != "", got.job.Status, got.job.Outcome)
							if got.taker == "" { // else a free one that comes before spares the others the question
								said += fmt.Sprintf(", %d adds, sent %v", got.job.Adds, got.sent)
							}
							if want == "" {
								want = said
							}
							if said != want {
								t.Errorf("%v:\n %s, in the first order\n %s", order, said, want)
							}
						}
					})
				}
			}
		}
	}
}

// The first account is paused only after the second one has said no, and the third one is
// full until then. In every order of the three the third gets the release as soon as it
// has room: for a search that has used its ten, and for a season.
func TestPausedAfterANo(t *testing.T) {
	ids := []string{"one", "two", "three"}
	for _, order := range orders {
		for _, season := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v, season %t", order, season), func(t *testing.T) {
				var s *Sources
				var w *turning
				var j keep.Job
				if season {
					w = newTurning(t, 2, 2)
					s = &w.Sources
				} else {
					base, first := execution(t)
					base.Usenet, s, j = nil, &base, first
					base.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return rankedRows(12), nil }
				}
				h := newHousehold(t, s, "one", "two", "three")
				h.order = []string{ids[order[0]], ids[order[1]], ids[order[2]]}
				start := h.now
				h.known("one", start.Add(time.Hour))
				h.answer["two"] = says(true, core.ErrNotCached)
				h.known("three", start.Add(2*time.Hour))
				out := h.goesOut()
				for range 60 {
					if h.now.Sub(start) >= time.Hour {
						h.answer["one"] = says(false, until(start.Add(100*time.Hour), core.ErrDownloadPaused))
					}
					var wait time.Duration
					if season {
						wait = w.turns()
					} else {
						if j, _ = turn(t, *s, j); j.Outcome == keep.JobDownloading || j.Status != keep.JobParked {
							break
						}
						wait = j.WaitUntil.Sub(h.now)
					}
					if n := len(*out); n > 0 && (*out)[n-1].account == "three" || h.now.Sub(start) > 5*time.Hour {
						break
					}
					h.now = h.now.Add(max(0, wait) + time.Second)
				}
				last := (*out)[len(*out)-1]
				if last.account != "three" || last.at.Sub(start).Truncate(time.Minute) != 2*time.Hour {
					t.Errorf("the last went to %s after %s: %+v", last.account, last.at.Sub(start), j)
				}
			})
		}
	}
}
