package match

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// A verified finished copy binds on any account while the job's own add is
// open. The add is not settled by that match: reconciliation follows it, and
// closes it once its item is known, with the binding unchanged and nothing
// removed. An automatic job takes any release it accepts. A pick takes only
// its own: here a second item of the same content. An item that can be the
// add's own is left to the add.
func TestCopyBindsWhileAddOpen(t *testing.T) {
	const transfer, uncertain, unreadable = "own add in transfer", "own add's item not known", "own add's row unreadable"
	for _, account := range []string{"same account", "other account"} {
		for _, own := range []string{transfer, uncertain, unreadable} {
			for _, picked := range []bool{false, true} {
				t.Run(fmt.Sprint(account, "/", own, "/picked ", picked), func(t *testing.T) {
					ctx := t.Context()
					s, j := execution(t)
					rows := rankedRows(2)
					s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return rows, nil }
					if picked {
						j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rows[0]).encode()
						j = must(s.Store.UpdateJob(ctx, j))
					}
					one := s.Inventories(ctx)[0]
					one.Files = func(_ context.Context, _, id string) ([]debrid.KeepFile, error) {
						if id != "copy" {
							return nil, debrid.ErrListIncomplete
						}
						return []debrid.KeepFile{file(member)}, nil
					}
					two := one
					two.ProviderID, two.Fingerprint = "two", "second"
					accounts := []debrid.KeepInventory{one, two}
					s.Inventories = func(context.Context) []debrid.KeepInventory { return accounts }
					adds := 0
					s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
						adds++
						check(t, authorize(ctx, id, q))
						if own == uncertain {
							return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepUncertain}, errors.New("connection lost")
						}
						return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepPending, ItemID: "mine"}, nil
					}
					s.Claim = func(context.Context, string, string, string, string, string) (debrid.KeepClaim, bool, error) {
						return debrid.KeepClaim{}, false, nil
					}
					j = finish(t, s, j, s.NewPass().Run(ctx, j))
					if open := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)); adds != 1 || len(open) != 1 || (open[0].ItemID == "mine") != (own != uncertain) {
						t.Fatalf("own add: %d sent, open %+v", adds, open)
					}

					if own == unreadable {
						must(dbOf(s.Store).ExecContext(ctx, `UPDATE keep_dispatches SET selected='x'`))
					}

					// A finished copy: another release, or a pick's own content.
					content := rows[1].TorrentInfoHash()
					if picked {
						content = rows[0].TorrentInfoHash()
					}
					items := func(at string) map[string][]debrid.KeepItem {
						m := map[string][]debrid.KeepItem{}
						if at == "one" && own != uncertain {
							m[rows[0].TorrentInfoHash()] = []debrid.KeepItem{{ID: "mine", State: debrid.ObservedTransfer}}
						}
						if (at == "one") == (account == "same account") {
							m[content] = append(m[content], debrid.KeepItem{ID: "copy", State: debrid.ObservedFinished})
						}
						return m
					}
					accounts[0].Items, accounts[1].Items = items("one"), items("two")
					j = leaseJob(t, s, j)
					r := s.NewPass().Run(ctx, j)
					if r.Settle != nil {
						t.Fatalf("the match settles the add: %+v", r.Settle)
					}
					if picked && own == uncertain && account == "same account" {
						// It can be the item this very add made.
						if !errors.Is(r.Err, keep.ErrTitleAddOpen) || r.Publish != nil {
							t.Fatalf("an item that can be the add's own: %+v", r)
						}
						return
					}
					j = finish(t, s, j, r)
					bound := func() keep.Binding {
						t.Helper()
						b := must(s.Store.Bindings(ctx, j.KeepID))[0]
						if b.HoldID == 0 || must(s.Store.Hold(ctx, b.HoldID)).ContentKey != content {
							t.Fatalf("binding %+v, job %+v, %v", b, j, r.Err)
						}
						if routes := must(s.Store.AllRoutes(ctx, b.HoldID)); len(routes) != 1 || routes[0].ItemID != "copy" || routes[0].Origin != keep.OriginMatched {
							t.Fatalf("routes %+v", routes)
						}
						return b
					}
					before := bound()
					by := keep.BoundByMatch
					if picked {
						by = keep.BoundByPick
					}
					open := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
					if before.BoundBy != by || len(open) != 1 || adds != 1 || j.Status != keep.JobDone {
						t.Fatalf("binding %+v, open %+v, %d sent, job %+v", before, open, adds, j)
					}

					if own == unreadable {
						return // no reading settles an unreadable row
					}

					// The add finishes later: its row closes, nothing else moves.
					now := open[0].AuthorizedAt.Add(keep.DispatchSendBound + keep.DispatchSendWindow + keep.DispatchReadAfter + time.Hour)
					s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
					in := keep.Settlement{DispatchID: open[0].ID, Reading: keep.Reading{State: keep.ReadLookup, At: now, Item: keep.ItemUsable, ItemID: "mine"}}
					must(s.Store.SettleDispatch(ctx, keep.Settler{Node: "leader"}, in, runner.Continuation(runner.Result{})))
					if open := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)); len(open) != 0 {
						t.Fatalf("still open: %+v", open)
					}
					if after := bound(); after.Revision != before.Revision {
						t.Fatalf("binding %+v, was %+v", after, before)
					}
				})
			}
		}
	}
}

// A pick never takes a finished copy of another release while its own add
// is open.
func TestPickKeepsItsReleaseWhileAddOpen(t *testing.T) {
	ctx := t.Context()
	s, j := execution(t)
	rows := rankedRows(2)
	j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rows[0]).encode()
	j = must(s.Store.UpdateJob(ctx, j))
	s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return rows, nil }
	s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		check(t, authorize(ctx, id, q))
		return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepPending, ItemID: "mine"}, nil
	}
	j = finish(t, s, j, s.NewPass().Run(ctx, j))
	a := s.Inventories(ctx)[0]
	a.Items = map[string][]debrid.KeepItem{rows[0].TorrentInfoHash(): {{ID: "mine", State: debrid.ObservedTransfer}}, rows[1].TorrentInfoHash(): {{ID: "item", State: debrid.ObservedFinished}}}
	s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
	j = finish(t, s, leaseJob(t, s, j), s.NewPass().Run(ctx, must(s.Store.Job(ctx, j.ID))))
	if b := must(s.Store.Bindings(ctx, j.KeepID))[0]; b.HoldID != 0 || j.Outcome != keep.JobDownloading {
		t.Fatalf("binding %+v, job %+v", b, j)
	}
}

// A finished disc release binds by its one image, as the add chose it; a
// disc folder and two images bind nothing.
func TestDiscReleaseBinding(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files []string
		want  string
	}{
		{"one image", []string{"The.Signal.iso", "info.txt"}, "The.Signal.iso"},
		{"two images", []string{"Disc1.iso", "Disc2.iso"}, ""},
		{"disc folder", []string{"BDMV/STREAM/00001.m2ts"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			film := core.Title{Key: j.TitleKey, Type: core.TypeMovie, Title: "The Signal", Year: 1999}
			s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return &film, nil }
			rel := core.Release{ID: "disc", IndexerID: "idx", InfoHash: rankedHash(0), Protocol: core.ProtocolTorrent, Name: "The.Signal.1999.COMPLETE.BLURAY.1080p"}
			s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return []core.Release{rel}, nil }
			a := s.Inventories(ctx)[0]
			a.Items = map[string][]debrid.KeepItem{rel.InfoHash: {{ID: "item", State: debrid.ObservedFinished}}}
			a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
				var out []debrid.KeepFile
				for _, name := range tc.files {
					out = append(out, file(name))
				}
				return out, nil
			}
			s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
			j = finish(t, s, j, s.NewPass().Run(ctx, j))
			if b := must(s.Store.Bindings(ctx, j.KeepID))[0]; (b.HoldID != 0) != (tc.want != "") || b.FilePath != tc.want {
				t.Fatalf("binding %+v, job %+v", b, j)
			}
		})
	}
}
