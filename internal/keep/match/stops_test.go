package match

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// What ends each stop of a file selection. A new reason, here or in the
// provider layer, fails this test until it has a rule and a row.
func TestEverySelectionStopHasARule(t *testing.T) {
	want := map[string]keep.StopRule{
		"adds disabled":                                            keep.StopDisprovable,
		"download permission unavailable":                          keep.StopDisprovable,
		"cached only without removal of uncached torrents":         keep.StopDisprovable,
		"account unavailable":                                      keep.StopDisprovable,
		"selection unavailable on this installation":               keep.StopDisprovable,
		"creation not confirmed":                                   keep.StopDisprovable,
		"creation or item identity not confirmed":                  keep.StopDisprovable,
		"another installation":                                     keep.StopDisprovable,
		"unsupported provider":                                     keep.StopWaits,
		"invalid stored file target":                               keep.StopWaits,
		"a private item on the account waits for a file selection": keep.StopWaits,
		"an item on the account waits for a file selection":        keep.StopTimed,
		"permission denied":                                        keep.StopOnAccount,
		"no selectable file":                                       keep.StopRepeats,
		"file blocked by the provider":                             keep.StopRepeats,
		"invalid selection":                                        keep.StopRepeats,
		"selections spent":                                         keep.StopEnds,
	}
	reasons := debrid.KeepSelectionStops()
	f := must(parser.ParseFile(token.NewFileSet(), "../stops.go", nil, 0))
	ast.Inspect(f, func(n ast.Node) bool {
		if v, ok := n.(*ast.ValueSpec); ok && len(v.Values) == 1 {
			if lit, ok := v.Values[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
				reasons = append(reasons, must(strconv.Unquote(lit.Value)))
			}
		}
		return true
	})
	for _, r := range reasons {
		if rule, ok := keep.StopRuleOf(r); !ok || rule != want[r] {
			t.Errorf("%q: rule %d, %v, want %d", r, rule, ok, want[r])
		}
	}
	for r := range want {
		if !slices.Contains(reasons, r) {
			t.Errorf("%q is nobody's reason", r)
		}
	}
	// A step names its reasons by these constants only.
	for _, name := range []string{"execute.go", "step.go"} {
		ast.Inspect(must(parser.ParseFile(token.NewFileSet(), name, nil, 0)), func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok && len(c.Args) == 1 {
				if f, ok := c.Fun.(*ast.Ident); ok && f.Name == "stop" {
					if lit, ok := c.Args[0].(*ast.BasicLit); ok {
						t.Errorf("%s: stop(%s) has no rule", name, lit.Value)
					}
				}
			}
			return true
		})
	}
}

// stopAccount answers the file selections as told, in order; the last
// answer stays. An item with no files lists none.
type stopAccount struct {
	ownAccount
	answers []string // ok, blocked, denied, lost
	asked   int
	filesAt time.Time // the first release's items list files from then on
	now     func() time.Time
}

func (a *stopAccount) RoundTrip(r *http.Request) (*http.Response, error) {
	reply := func(code int, body string) (*http.Response, error) {
		return &http.Response{Request: r, StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	if strings.HasPrefix(r.URL.Path, "/torrents/selectFiles/") && len(a.answers) > 0 {
		answer := a.answers[min(a.asked, len(a.answers)-1)]
		a.asked++
		a.cut = answer == "lost"
		switch answer {
		case "blocked":
			return reply(451, `{"error":"infringing_file","error_code":35}`)
		case "denied":
			return reply(403, `{"error":"permission_denied","error_code":9}`)
		}
	}
	if !a.filesAt.IsZero() {
		a.files[rankedHash(0)] = nil
		if !a.now().Before(a.filesAt) {
			a.files[rankedHash(0)] = []string{member}
		}
	}
	return a.ownAccount.RoundTrip(r)
}

// A title stopped at its file selection waits only as long as its reason
// has something to wait for. An add that ends is charged once, as it was at
// its send, its release is spent, and the next release is sent once, also
// after a restart in between; a pick ends with the reason.
func TestSelectionStopEnds(t *testing.T) {
	const day = 24 * time.Hour
	pair := []string{member, "Signal.S01E03.mkv"}
	for _, tc := range []struct {
		name    string
		files   []string
		answers []string      // of the first release's selections; then ok
		listed  time.Duration // when its item lists files; 0 from the start, <0 never
		valid   time.Duration // until then a resumed selection is invalid
		act     string        // retry, credentials, claim (found from then on) or finished (the item)

		unclaimed bool          // the add's claim was never written
		at        time.Duration // when that happens, and again a day later if again
		again     bool

		ends   bool // the add ends: the next release goes; else the first one binds
		stop   string
		before time.Duration // not ended or bound before
		after  time.Duration // but by then
		asked  int           // selections of the first release
		loses  bool          // the step that sends the last one can be lost
	}{
		{name: "pack and file blocked", files: pair, answers: []string{"blocked", "blocked", "ok"}, ends: true, stop: keep.StopBlocked, after: time.Hour, asked: 2, loses: true},
		{name: "file blocked, still blocked when the block ends", answers: []string{"blocked", "blocked", "ok"}, ends: true, stop: keep.StopBlocked, before: 7 * day, after: 7*day + time.Minute, asked: 2, loses: true},
		{name: "file blocked, free when the block ends", answers: []string{"blocked", "ok"}, stop: keep.StopBlocked, before: 7 * day, after: 7*day + time.Hour, asked: 2},
		{name: "no files, listed after two hours", answers: []string{"ok"}, listed: 2 * time.Hour, stop: keep.StopNoFile, before: 6 * time.Hour, after: 7 * time.Hour, asked: 1},
		{name: "no files, listed shortly before the day is over", answers: []string{"ok"}, listed: 23 * time.Hour, stop: keep.StopNoFile, before: day, after: day + time.Hour, asked: 1},
		{name: "invalid, valid shortly before the day is over", answers: []string{"lost", "ok"}, valid: 23 * time.Hour, stop: keep.StopInvalid, before: day, after: day + time.Hour, asked: 2},
		{name: "invalid, valid after two days", answers: []string{"lost", "ok"}, valid: 2 * day, ends: true, stop: keep.StopInvalid, before: day, after: day + time.Hour, asked: 1},
		{name: "no files, listed after two days", answers: []string{"ok"}, listed: 2 * day, ends: true, stop: keep.StopNoFile, before: day, after: day + time.Hour},
		{name: "no files, never listed", answers: []string{"ok"}, listed: -1, ends: true, stop: keep.StopNoFile, before: day, after: day + time.Hour},
		{name: "both answers lost", answers: []string{"lost", "lost", "ok"}, ends: true, stop: keep.StopSelectionsSpent, after: 2 * time.Hour, asked: 2, loses: true},
		{name: "account refuses, nothing changes", answers: []string{"denied"}, stop: keep.StopPermission, before: 20 * day, asked: 1},
		{name: "account refuses, credentials change", answers: []string{"denied", "ok"}, act: "credentials", at: 2 * day, ends: true, stop: keep.StopPermission, before: 2 * day, after: 2*day + time.Hour, asked: 1},
		{name: "account refuses, retry, allowed", answers: []string{"denied", "ok"}, act: "retry", at: 2 * day, stop: keep.StopPermission, before: 2 * day, after: 2*day + 30*time.Minute, asked: 2},
		{name: "account refuses, retry, refuses again, retry", answers: []string{"denied", "denied", "ok"}, act: "retry", at: 2 * day, again: true, ends: true, stop: keep.StopPermission, before: 3 * day, after: 3*day + 10*time.Minute, asked: 2},
		{name: "claim never written", answers: []string{"lost", "ok"}, unclaimed: true, ends: true, stop: keep.StopNotOurs, before: day, after: day + time.Hour, asked: 1},
		{name: "claim never written, both answers lost", files: pair, answers: []string{"blocked", "lost", "ok"}, unclaimed: true, ends: true, stop: keep.StopSelectionsSpent, after: 2 * time.Hour, asked: 2},
		{name: "claim never written, file blocked", answers: []string{"blocked", "ok"}, unclaimed: true, ends: true, stop: keep.StopBlocked, before: 7 * day, after: 7*day + time.Hour, asked: 1},
		{name: "claim never written, no files", answers: []string{"ok"}, listed: -1, unclaimed: true, ends: true, stop: keep.StopNoFile, before: day, after: day + time.Hour},
		{name: "claim read after two hours", answers: []string{"lost", "ok"}, unclaimed: true, act: "claim", at: 2 * time.Hour, stop: keep.StopNotOurs, before: 2 * time.Hour, after: 3 * time.Hour, asked: 2},
		{name: "claim never written, the item finishes", answers: []string{"lost", "ok"}, unclaimed: true, act: "finished", at: 2 * time.Hour, stop: keep.StopNotOurs, before: 2 * time.Hour, after: 3 * time.Hour, asked: 1},
	} {
		for _, picked := range []bool{false, true} {
			for _, crash := range []string{"", "before the end is stored", "before the next release"} {
				if crash != "" && !tc.ends || crash == "before the end is stored" && !tc.loses {
					continue
				}
				t.Run(fmt.Sprintf("%s, picked %v, restart %q", tc.name, picked, crash), func(t *testing.T) {
					t.Parallel()
					ctx := t.Context()
					account := &stopAccount{ownAccount: ownAccount{answer: "normal"}, answers: tc.answers}
					o := newOwnRunOn(t, &account.ownAccount, account, 2)
					account.now = func() time.Time { return o.now() }
					if tc.files != nil {
						account.files[rankedHash(0)] = tc.files
					}
					if tc.listed != 0 {
						account.filesAt = executionTime.Add(tc.listed)
						if tc.listed < 0 {
							account.filesAt = executionTime.Add(1000 * day)
						}
					}
					if tc.valid != 0 {
						resume := o.s.ResumeSelection
						o.s.ResumeSelection = func(ctx context.Context, id string, q debrid.KeepResume) error {
							if o.now().Before(executionTime.Add(tc.valid)) {
								return debrid.ErrKeepInvalid
							}
							return resume(ctx, id, q)
						}
					}
					if picked {
						o.j.Reason, o.j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
					}
					want, lost, dropped := crash == "before the end is stored", false, false
					var stops []string
					sawStop := func() {
						if s := o.j.SelectionStop; s != "" && !slices.Contains(stops, s) {
							stops = append(stops, s)
						}
					}
					first := func() bool { // the first release is still decided on
						open := o.open(t)
						return o.j.Status != keep.JobDone && o.j.Status != keep.JobFailed && !keep.Spent(o.j.Attempts, "r000", rankedHash(0)) &&
							(len(account.sends) == 0 || len(open) > 0)
					}
					run := func(until time.Duration) {
						for end := executionTime.Add(until); first(); sawStop() {
							if next := o.due(t); next.After(end) {
								o.setNow(end)
								return
							}
							at, read := o.next(t)
							open := o.open(t)
							last := tc.asked - 1
							if tc.files != nil {
								last = tc.asked - 2 // the pack and the file, in one step
							}
							if crash == "before the end is stored" && read == nil && account.asked == last && (len(open) == 0 || open[0].State == keep.DispatchResumeReady) {
								crash, lost = "", true
								if at.After(o.now()) {
									o.setNow(at)
								}
								o.step(t, true)
								continue
							}
							o.advance(t)
							if tc.unclaimed && !dropped && len(account.sends) > 0 && len(o.open(t)) > 0 {
								dropped = true
								must(o.sql.ExecContext(ctx, `CREATE TABLE kept_claims AS SELECT * FROM debrid_claims`))
								must(o.sql.ExecContext(ctx, `DELETE FROM debrid_claims`))
							}
						}
					}
					run(tc.before)
					if !first() && tc.before > 0 {
						t.Fatalf("over at %v: job %s %s, attempts %+v", o.now().Sub(executionTime), o.j.Status, o.j.Outcome, o.j.Attempts)
					}
					for n := 0; tc.act != "" && (n == 0 || n == 1 && tc.again); n++ {
						o.setNow(executionTime.Add(tc.at + time.Duration(n)*day))
						switch tc.act {
						case "credentials":
							o.key = "other-key-456"
							o.restart(t)
						case "claim":
							must(o.sql.ExecContext(ctx, `INSERT INTO debrid_claims SELECT * FROM kept_claims`))
						case "finished":
							account.statuses[0] = "downloaded"
						default:
							batch, err := keep.Service{Store: o.s.Store}.Act(ctx, keep.Principal{ID: 1, Role: admins.Role{Permissions: []string{"sources.manage"}}}, o.j.TitleKey, keep.ActionRetry)
							check(t, err)
							if o.j = must(o.s.Store.Job(ctx, o.j.ID)); batch != o.j.Batch {
								t.Fatal("another job took the title")
							}
						}
						if n == 0 && tc.again {
							run(tc.at + day)
						}
					}
					if tc.after > 0 {
						by := tc.after
						if want {
							by += time.Hour // the lost step's lease ends and its add is read first
						}
						run(by)
						if first() {
							t.Fatalf("still waiting at %v: job %s %s %q until %v, open %+v", o.now().Sub(executionTime), o.j.Status, o.j.Outcome, o.j.SelectionStop, o.j.WaitUntil.Sub(executionTime), o.open(t))
						}
					}
					if tc.before > 0 && !slices.Contains(stops, tc.stop) || lost != want {
						t.Fatalf("stopped for %q, want %q; a step lost: %v, want %v", stops, tc.stop, lost, want)
					}
					if n := account.asked; n != tc.asked {
						t.Fatalf("%d selections of the first release, want %d", n, tc.asked)
					}
					if tc.after == 0 {
						if o.j.SelectionStop != tc.stop || o.j.Park != keep.ParkEvidence || len(account.sends) != 1 {
							t.Fatalf("job %+v, sent %v", o.j, account.sends)
						}
						return
					}
					if crash == "before the next release" {
						o.restart(t)
					}
					o.drive(t, time.Hour)
					sends, status := 1, keep.JobDone
					if tc.ends && !picked {
						sends = 2
					} else if tc.ends {
						status = keep.JobFailed
						if o.j.SelectionStop == "" {
							t.Errorf("the pick failed without its reason: %+v", o.j)
						}
					}
					if len(account.sends) != sends || o.j.Adds != sends || o.j.Status != status || len(account.removed) != 0 || len(o.open(t)) != 0 {
						t.Fatalf("sent %v, removed %v, job %+v", account.sends, account.removed, o.j)
					}
				})
			}
		}
	}
}
