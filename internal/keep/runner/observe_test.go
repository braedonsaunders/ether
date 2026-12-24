package runner

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// Only bound account routes have a deadline. Leadership changes resume it,
// and the last Unkeep returns the loop to timerless sleep.
func TestObserveLeader(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	var calls int
	h.rec = &Reconcile{Observe: func(ctx context.Context, id string, clock func(context.Context) (time.Time, error)) debrid.Observation {
		calls++
		return debrid.Observation{ProviderID: id, AccountFP: "a", CredentialFP: "cred", Kind: "kind", At: must(clock(ctx)), Current: func() bool { return true }, Coverage: debrid.CoveragePartial}
	}}
	h.step = bindAll
	h.start()
	h.idle()
	a := h.job(1, keep.Job{})
	h.settle()
	b := h.job(2, keep.Job{})
	first := h.settle()
	if first.wait != 6*time.Hour {
		t.Fatalf("first account wait = %v", first.wait)
	}
	h.c.cycle(t)
	if got := h.settle(); !got.deadline.Equal(first.deadline) {
		t.Fatalf("after restart: %v", got)
	}
	h.elapse(first)
	if got := h.settle(); got.wait != 6*time.Hour {
		t.Fatalf("next wait %v", got)
	}
	for _, job := range []keep.Job{a, b} {
		must(h.s.RemoveReason(ctx, job.KeepID, reason))
		if job.ID == a.ID {
			if s := h.settle(); !s.armed {
				t.Fatal("second keep lost its deadline")
			}
		}
	}
	h.quiet(h.idle())
	if calls != 1 || must(h.view.AccountIdentity(ctx, "p", "cred")) != "a" {
		t.Fatal("expected one shared reading and a stored identity", calls)
	}
}

func TestObservePark(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		user string
	}{
		{"disabled", debrid.ErrUnsupported, ""}, {"locked", debrid.ErrAuth, ""}, {"swap", nil, "b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			renewed := false
			h.rec = &Reconcile{Observe: func(ctx context.Context, id string, clock func(context.Context) (time.Time, error)) debrid.Observation {
				if renewed {
					return debrid.Observation{ProviderID: id, Kind: "kind", AccountFP: "a", CredentialFP: "new", Current: func() bool { return true }, Coverage: debrid.CoveragePartial, At: must(clock(ctx))}
				}
				renewed = true
				return debrid.Observation{ProviderID: id, Kind: "kind", AccountFP: tc.user, CredentialFP: "new", Current: func() bool { return true }, Coverage: debrid.CoverageComplete, Absence: true, At: must(clock(ctx)), Err: tc.err}
			}}
			h.step = bindAll
			j := h.job(1, keep.Job{})
			h.start()
			h.elapse(h.settle())
			if tc.err == nil {
				h.quiet(h.idle())
			} else {
				retry := h.settle()
				if retry.wait != 24*time.Hour {
					t.Fatalf("retry after %v", retry.wait)
				}
				h.elapse(retry)
				next := h.settle()
				if next.wait != 6*time.Hour {
					t.Fatal("renewed account", next.wait)
				}
				h.quiet(next)
				if must(h.view.AccountIdentity(t.Context(), "p", "new")) != "a" {
					t.Fatal("renewal not read")
				}
			}
			ctx := t.Context()
			b := must(h.view.Bindings(ctx, j.KeepID))[0]
			if r := must(h.view.AllRoutes(ctx, b.HoldID))[0]; r.Misses != 0 || r.Status != keep.RoutePresent {
				t.Fatal(r)
			}
		})
	}
}

// A provider name never grants negative authority. Exercise the same
// scheduled route against every kind, including reversed authority.
func TestObserveProof(t *testing.T) {
	for _, tc := range []struct {
		name     string
		coverage debrid.Coverage
		absence  bool
		err      error
		want     int
	}{
		{"realdebrid", debrid.CoverageComplete, true, nil, 1},
		{"alldebrid", debrid.CoverageComplete, true, nil, 1},
		{"torrin", debrid.CoverageComplete, false, nil, 0},
		{"torbox", debrid.CoverageComplete, false, nil, 0},
		{"offcloud", debrid.CoverageComplete, false, nil, 0},
		{"debridlink", debrid.CoverageComplete, false, nil, 0},
		{"other", debrid.CoverageComplete, true, nil, 1},
		{"realdebrid", debrid.CoverageComplete, false, nil, 0},
		{"partial", debrid.CoveragePartial, true, nil, 0},
		{"failed", debrid.CoverageFailed, true, debrid.ErrTransport, 0},
		{"error", debrid.CoverageComplete, true, debrid.ErrTransport, 0},
	} {
		t.Run(fmt.Sprintf("%s-absence-%v", tc.name, tc.absence), func(t *testing.T) {
			h := newHarness(t)
			ctx := t.Context()
			h.rec = &Reconcile{Observe: func(ctx context.Context, id string, clock func(context.Context) (time.Time, error)) debrid.Observation {
				return debrid.Observation{ProviderID: id, Kind: tc.name, AccountFP: "a", CredentialFP: "cred", Current: func() bool { return true }, Coverage: tc.coverage, Absence: tc.absence, At: must(clock(ctx)), Err: tc.err}
			}}
			h.step = func(_ context.Context, j keep.Job) Result {
				return Result{Verdict: Matched, Publish: func(ctx context.Context, s *keep.Store, cur keep.Job) error {
					return s.Publish(ctx, cur, keep.Hold{Protocol: "torrent", ContentKey: "0123456789012345678901234567890123456789"}, keep.Route{ProviderID: "p", AccountFP: "a", ItemID: "1", Origin: keep.OriginMatched, Status: keep.RoutePresent}, keep.Binding{BoundBy: keep.BoundByMatch})
				}}
			}
			j := h.job(1, keep.Job{})
			h.start()
			h.elapse(h.settle())
			h.quiet(h.settle())
			b := must(h.view.Bindings(ctx, j.KeepID))[0]
			if r := must(h.view.AllRoutes(ctx, b.HoldID))[0]; r.Misses != tc.want || r.Status != keep.RoutePresent || h.visited(j.ID) != 1 {
				t.Fatal(r)
			}
		})
	}
}

func TestObserveFreezeNotice(t *testing.T) {
	h := newHarness(t)
	log := recordWarnings(t)
	h.rec = &Reconcile{Observe: func(ctx context.Context, id string, clock func(context.Context) (time.Time, error)) debrid.Observation {
		return debrid.Observation{ProviderID: id, Kind: "kind", AccountFP: "a", CredentialFP: "cred", Current: func() bool { return true }, Coverage: debrid.CoverageComplete, Absence: true, At: must(clock(ctx))}
	}}
	h.step = bindAll
	j := h.job(1, keep.Job{})
	h.job(2, keep.Job{})
	h.job(3, keep.Job{})
	h.start()
	s := h.settle()
	for range 3 {
		h.elapse(s)
		s = h.settle()
	}
	h.quiet(s)
	if got := matching(log.take(), "account losses frozen"); got != 1 {
		t.Fatal("freeze notices", got)
	}
	ctx := t.Context()
	b := must(h.view.Bindings(ctx, j.KeepID))[0]
	if r := must(h.view.AllRoutes(ctx, b.HoldID))[0]; r.Status != keep.RoutePresent || h.visited(j.ID) != 1 {
		t.Fatal(r)
	}
}

func TestObserveListingEvidence(t *testing.T) {
	for _, tc := range []struct {
		name    string
		kind    debrid.ItemKind
		state   debrid.ObservedState
		present bool
	}{
		{"downloaded", debrid.ObservedTorrent, debrid.ObservedFinished, true},
		{"pending", debrid.ObservedTorrent, debrid.ObservedTransfer, false},
		{"queued", debrid.ObservedQueue, debrid.ObservedTransfer, false},
		{"failed", debrid.ObservedTorrent, debrid.ObservedFailed, false},
		{"unknown", debrid.ObservedTorrent, debrid.ObservedUnknown, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := debrid.Observation{Rows: []debrid.ObservedItem{{ID: "1", Hash: "hash", Kind: tc.kind, State: tc.state}}}
			l := listing(o)
			if l.CanMiss || (l.Items["1"].Status == keep.RoutePresent) != tc.present || l.Uncertain["hash"] == tc.present {
				t.Fatal(l)
			}
		})
	}
}

func TestAccountWaitReload(t *testing.T) {
	for _, replacement := range []string{"", "different", "cred"} {
		t.Run("credential-"+replacement, func(t *testing.T) {
			h := newHarness(t)
			ctx := t.Context()
			check(t, h.s.RememberAccount(ctx, "p", "cred", "a", func() bool { return true }))
			credential := "cred"
			h.rec = &Reconcile{Credentials: func() map[string]string {
				if credential == "" {
					return map[string]string{}
				}
				return map[string]string{"p": credential}
			}, Observe: func(context.Context, string, func(context.Context) (time.Time, error)) debrid.Observation {
				panic("unexpected account read")
			}}
			start := h.now()
			j := h.job(1, keep.Job{Status: keep.JobParked, Outcome: keep.JobWaiting, WaitProviderID: "p", WaitAccountFP: "a", FlagAt: start.Add(6 * time.Hour), WaitUntil: start.Add(48 * time.Hour)})
			h.start()
			first := h.settle()
			if first.wait != 6*time.Hour {
				t.Fatal(first)
			}
			credential = replacement
			if replacement != "" {
				h.step = func(context.Context, keep.Job) Result {
					return Result{WaitProviderID: "p", WaitAccountFP: "a", Err: &core.SourceCooldownError{Until: start.Add(48 * time.Hour), Cause: core.ErrDownloadLimit}}
				}
			}
			r := Runner{Store: h.s, Reconcile: h.rec}
			r.AccountsChanged(ctx)
			next := h.settle()
			got := must(h.view.Job(ctx, j.ID))
			if replacement != "" {
				// It looks again, for another account may be there, and goes on waiting.
				if next.wait != first.wait || !got.FlagAt.Equal(start.Add(6*time.Hour)) || h.visited(j.ID) != 1 {
					t.Fatal("lost wait", got)
				}
			} else if next.armed || !got.FlagAt.IsZero() || got.WaitAccountFP != "" || got.Status != keep.JobDone {
				t.Fatal("old wait", got)
			}
		})
	}
}

func TestObserveIdentity(t *testing.T) {
	for _, path := range []string{"scheduled", "hook"} {
		for _, failed := range []bool{false, true} {
			for _, tc := range []struct {
				name, user string
				current    bool
			}{
				{"same", "a", true},
				{"swap", "b", true},
				{"stale", "b", false},
			} {
				t.Run(fmt.Sprintf("%s/%s/failed=%v", path, tc.name, failed), func(t *testing.T) {
					h := newHarness(t)
					ctx := t.Context()
					check(t, h.s.RememberAccount(ctx, "p", "old", "a", func() bool { return true }))
					start := h.now()
					j := h.job(1, keep.Job{Status: keep.JobParked, Outcome: keep.JobWaiting, WaitProviderID: "p", WaitAccountFP: "a", FlagAt: start.Add(24 * time.Hour), WaitUntil: start.Add(48 * time.Hour)})
					copyJob := h.job(2, keep.Job{})
					check(t, h.s.Publish(ctx, copyJob, keep.Hold{Protocol: "torrent", ContentKey: settleHash}, keep.Route{ProviderID: "p", AccountFP: "a", ItemID: "1", Origin: keep.OriginMatched, Status: keep.RoutePresent, SeenAt: start}, keep.Binding{BoundBy: keep.BoundByMatch}))
					h.clock.add(6 * time.Hour)
					o := debrid.Observation{ProviderID: "p", Kind: "realdebrid", CredentialFP: "new", AccountFP: tc.user, Current: func() bool { return tc.current }, At: h.now(), Coverage: debrid.CoverageComplete, Absence: true}
					if failed {
						o.Coverage, o.Err = debrid.CoverageFailed, debrid.ErrAuth
					} else {
						o.Rows = []debrid.ObservedItem{{ID: "1", Hash: settleHash, Kind: debrid.ObservedTorrent, State: debrid.ObservedFinished}}
					}
					w := worker{store: h.s, rec: &Reconcile{Observe: func(context.Context, string, func(context.Context) (time.Time, error)) debrid.Observation { return o }}}
					if path == "scheduled" {
						check(t, w.observe(ctx))
					} else {
						check(t, w.remember(ctx, o))
					}
					key, user := "new", tc.user
					if !tc.current {
						key, user = "old", "a"
					}
					if got := must(h.s.AccountIdentity(ctx, "p", key)); got != user {
						t.Errorf("remembered user %q, want %q", got, user)
					}
					got := must(h.s.Job(ctx, j.ID))
					if user == "b" {
						if got.WaitAccountFP != "" || !got.FlagAt.IsZero() {
							t.Error("former account can still flag")
						}
					} else if got.WaitAccountFP != "a" || !got.FlagAt.Equal(j.FlagAt) || !got.WaitUntil.Equal(j.WaitUntil) {
						t.Error("lost account wait")
					}
					b := must(h.s.Bindings(ctx, copyJob.KeepID))[0]
					r := must(h.s.AllRoutes(ctx, b.HoldID))[0]
					if r.Misses != 0 || r.SeenAt.Equal(o.At) != (!failed && tc.current && tc.user == "a") {
						t.Fatal(r)
					}
				})
			}
		}
	}
}
