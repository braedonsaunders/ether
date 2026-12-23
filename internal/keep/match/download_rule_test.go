package match

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/vault"
)

// The rule for a request that can start a download, over a whole job on a
// Real-Debrid account, which serves a torrent only once its files are
// selected. Dead content is no progress for anyone: an add open for it is
// closed as unusable in every state of its item, and the next release has
// its turn. A release recorded as private is not sent. With downloads off
// and nothing removing an uncached item, nothing is sent and the title says
// which settings it waits for. An item that turns private after a
// cached-only add is removed; one that stays is named on the title.
func TestDownloadRuleOverAJob(t *testing.T) {
	first := rankedHash(0)
	markPrivate := func(t *testing.T, s Sources) {
		rel := pack
		rel.InfoHash, rel.Private = first, true
		must(s.Vault.Put(core.WithExplicitPlay(t.Context()), vault.TorrentRecord(rel, []vault.TorrentFile{{Path: member, Size: 1 << 30}}, nil)))
	}
	// at runs f at the first selection request, after the add.
	at := func(o *ownRun, f func()) {
		o.s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
			record := q.AuthorizeSelect
			q.AuthorizeSelect = func(ctx context.Context, sel debrid.KeepSelection) error {
				err := record(ctx, sel)
				if f != nil {
					f()
				}
				f = nil
				return err
			}
			return o.svc.AcquireForKeep(ctx, id, q)
		}
	}
	for _, tc := range []struct {
		name     string
		off      bool // downloads off
		stays    bool // uncached items are not removed
		stranger string
		after    string // an item's status once selected
		run      func(t *testing.T, o *ownRun)
		sends    int // of the first release's torrent
		bound    string
		stop     string
		removed  []string
	}{
		{name: "dead, another add's item downloading", stranger: "downloading",
			run: func(t *testing.T, o *ownRun) { markDead(t, o.s, first) }, bound: "77"},
		{name: "dead while its own item downloads", after: "downloading",
			run: func(t *testing.T, o *ownRun) {
				o.step(t, false)
				markDead(t, o.s, first)
				o.account.after = ""
			}, sends: 1, bound: "78"},
		{name: "dead while its own item finished", after: "downloading",
			run: func(t *testing.T, o *ownRun) {
				o.step(t, false)
				markDead(t, o.s, first)
				o.account.after, o.account.statuses[0] = "", "downloaded"
			}, sends: 1, bound: "78"},
		{name: "dead while it waits for its selection, after a restart",
			run: func(t *testing.T, o *ownRun) {
				at(o, func() { o.account.cut = true })
				o.step(t, true)
				markDead(t, o.s, first)
				o.account.cut = false
			}, sends: 1, bound: "78"},
		{name: "dead while the title is parked at its selection",
			run: func(t *testing.T, o *ownRun) {
				allowed := true
				o.s.Download = func() bool { return allowed }
				at(o, func() { allowed = false })
				o.step(t, false)
				if o.j.SelectionStop != "download permission unavailable" {
					t.Fatalf("not parked: %+v", o.j)
				}
				o.stops = nil
				allowed = true
				markDead(t, o.s, first)
			}, sends: 1, bound: "78"},
		{name: "recorded as private", run: func(t *testing.T, o *ownRun) { markPrivate(t, o.s); core.ForgetPrivateHashes() }, bound: "77"},
		{name: "recorded as private, cached only", off: true, run: func(t *testing.T, o *ownRun) { markPrivate(t, o.s); core.ForgetPrivateHashes() }, bound: "77"},
		{name: "cached only", off: true, sends: 1, bound: "77"},
		{name: "cached only, not cached: removed", off: true, after: "downloading",
			run: func(t *testing.T, o *ownRun) {
				at(o, nil)
				o.step(t, false)
				o.account.after = ""
			}, sends: 1, bound: "78", removed: []string{"77"}},
		{name: "cached only, nothing removed", off: true, stays: true, stop: debrid.KeepStopTrial},
		{name: "removal turned off between add and selection", off: true,
			run: func(t *testing.T, o *ownRun) {
				at(o, func() {
					cfg := o.svc.Config()
					cfg.RemoveUncached = false
					o.svc.UpdateConfig(cfg)
				})
				o.step(t, false)
			}, sends: 1, stop: debrid.KeepStopTrial},
		{name: "turns private between add and selection, cached only", off: true,
			run:   func(t *testing.T, o *ownRun) { at(o, func() { markPrivate(t, o.s) }); o.step(t, false) },
			sends: 1, bound: "78", removed: []string{"77"}},
		{name: "turns private between add and selection, cached only, nothing removed any more", off: true,
			run: func(t *testing.T, o *ownRun) {
				at(o, func() {
					markPrivate(t, o.s)
					cfg := o.svc.Config()
					cfg.RemoveUncached = false
					o.svc.UpdateConfig(cfg)
				})
				o.step(t, false)
			}, sends: 1, stop: debrid.KeepStopTrial}, // the trial is over; the next release waits for the settings
		{name: "turns private between add and selection",
			run:   func(t *testing.T, o *ownRun) { at(o, func() { markPrivate(t, o.s) }); o.step(t, false) },
			sends: 1, stop: "a private item on the account waits for a file selection"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(core.ForgetPrivateHashes)
			ctx := t.Context()
			account := &ownAccount{answer: "normal", stranger: tc.stranger}
			account.after = tc.after
			o := newOwnRun(t, account, 2)
			o.removal = !tc.stays
			o.restart(t)
			o.s.Download = func() bool { return !tc.off }
			if tc.run != nil {
				tc.run(t, o)
			}
			o.drive(t, 24*time.Hour)
			sends := 0
			for _, h := range account.sends {
				if h == first {
					sends++
				}
			}
			bound := ""
			if b := must(o.s.Store.Bindings(ctx, o.j.KeepID)); len(b) == 1 && b[0].HoldID != 0 {
				bound = must(o.s.Store.AllRoutes(ctx, b[0].HoldID))[0].ItemID
			}
			if sends != tc.sends || bound != tc.bound || !slices.Equal(account.removed, tc.removed) || o.j.SelectionStop != tc.stop {
				t.Fatalf("sent %d, bound %q, removed %v, stop %q; job %+v, open %+v", sends, bound, account.removed, o.j.SelectionStop, o.j, o.open(t))
			}
			if tc.stop == debrid.KeepStopTrial && tc.sends == 0 {
				if len(account.sends) != 0 || !o.j.WaitUntil.After(o.now()) {
					t.Fatalf("sent %v, job %+v; want a wait with an end", account.sends, o.j)
				}
				// Either setting ends the wait.
				o.s.Download = func() bool { return true }
				o.setNow(o.j.WaitUntil)
				o.drive(t, time.Hour)
				if o.j.Status != keep.JobDone || o.j.SelectionStop != "" {
					t.Fatalf("job %+v", o.j)
				}
			}
			if tc.stop != "" && tc.sends == 1 && len(account.selects) != 0 {
				t.Fatalf("selected %v", account.selects)
			}
		})
	}
}

// A record that cannot be read is no answer: nothing is sent and an open
// add waits.
func TestDownloadRuleUnreadableRecord(t *testing.T) {
	account := &ownAccount{answer: "normal"}
	o := newOwnRun(t, account, 1)
	unreadable := errors.New("vault unavailable")
	o.s.Vault = unreadableVault{o.s.Vault, unreadable}
	o.j = leaseJob(t, o.s, o.j)
	if r := o.s.NewPass().Run(t.Context(), o.j); !errors.Is(r.Err, unreadable) || len(account.sends) != 0 {
		t.Fatalf("%+v, sent %v", r, account.sends)
	}
	got := Reduce(rcDispatch(nil), Evidence{ContentErr: unreadable})
	if got.Reading.State != keep.ReadFailed {
		t.Fatalf("%+v", got)
	}
}

type unreadableVault struct {
	vault.Store
	err error
}

func (v unreadableVault) Entry(context.Context, vault.Key) (vault.Entry, error) {
	return vault.Entry{}, v.err
}
