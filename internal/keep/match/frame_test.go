package match

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/vault"
)

// A file in a replacement frame can have the same path but different size.
// Neither an ordinary match nor a new provider item can certify it.
func TestBindingFrame(t *testing.T) {
	for _, mode := range []string{"match", "private", "created", "adopt", "changed match", "changed created", "changed adopt"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			rel := rankedRows(1)[0]
			rel.Private = mode == "private"
			s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return []core.Release{rel}, nil }
			a := s.Inventories(ctx)[0]
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				check(t, authorize(ctx, id, q))
				if mode == "adopt" || mode == "changed adopt" {
					return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepPending, ItemID: "item"}, nil
				}
				return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepReady, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
			}
			if mode == "adopt" || mode == "changed adopt" {
				j = leaseJob(t, s, settle(t, s, j, s.NewPass().Run(ctx, j)))
			}
			if mode != "created" && mode != "changed created" {
				a.Items = map[string][]debrid.KeepItem{rel.InfoHash: {{ID: "item"}}}
				s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
			}
			r := s.NewPass().Run(ctx, j)
			if r.Release == nil {
				t.Fatal("no verified descriptor", r)
			}
			defer r.Release()
			changed := strings.HasPrefix(mode, "changed")
			if changed {
				must(s.Vault.Put(ctx, vault.TorrentRecord(rel, []vault.TorrentFile{{Path: member, Size: 7}}, nil)))
			}
			var err error
			if r.Settle != nil {
				_, err = s.Store.SettleDispatch(ctx, keep.Settler{Node: j.OwnerNode, Owner: j}, *r.Settle, runner.Continuation(r))
			} else {
				err = r.Publish(ctx, s.Store, j)
			}
			b := must(s.Store.Bindings(ctx, j.KeepID))[0]
			if changed {
				if !errors.Is(err, keep.ErrStale) || b.HoldID != 0 {
					t.Fatal("replacement bound", b, err)
				}
				return
			}
			check(t, err)
			h := must(s.Store.Hold(ctx, b.HoldID))
			h.ReleaseID = "another episode"
			must(s.Store.PutHold(ctx, h))
			var m keep.Mirror
			check(t, m.Rebuild(ctx, s.Store))
			if got, ok := m.Lookup(j.TitleKey, keep.AutoSlot, nil); !ok || got.ReleaseID != rel.ID {
				t.Error("mirror used another release", got)
			}
			check(t, s.Store.RememberAccount(ctx, a.ProviderID, a.CredentialFP, a.Fingerprint, func() bool { return true }))
			page := must(s.Store.Page(ctx, 0, 1, keep.Evidence{Configured: map[string]string{a.ProviderID: a.CredentialFP}}))
			row := page.Keeps[0].Rows[0]
			if row.State.Kind != keep.Ready || row.Hold.ReleaseID != rel.ID {
				t.Fatalf("page = %v, release = %q", row.State, row.Hold.ReleaseID)
			}
		})
	}
}
