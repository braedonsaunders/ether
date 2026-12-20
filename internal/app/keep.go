package app

import (
	"context"

	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// Build the store before debrid so even startup cleanup sees Keep's
// references. Only a full server runs the leader loop.
func (a *App) initKeep(installID string) {
	store := keep.NewStore(a.db, nil)
	a.keepRunner = runner.Runner{Store: store, Cluster: a.cluster,
		NewPass: func(leader *keep.Store) runner.Step {
			return match.Sources{
				Title: a.catalog.Get, Search: a.resolver.SearchForKeep, Vault: a.vault,
				Inventories: a.debrid.KeepInventories, Add: a.debrid.AcquireForKeep,
				ResumeSelection: a.debrid.ResumeKeepSelection,
				Claim:           a.debrid.ReadKeepClaim, RemovalStarted: a.debrid.RemovalStarted,
				InstallID: installID, Download: !a.cfg.Read().Debrid.CachedOnly,
			}.LeaderPass(leader)
		},
	}
}

func (a *App) keepProtected(ctx context.Context, item debrid.KeepRemoval) (bool, error) {
	// Removal supplies one ID for either namespace. A collision keeps both.
	return a.keepRunner.Store.ItemProtected(ctx, keep.ItemRef{
		ClaimID: item.ClaimID, ProviderID: item.ProviderID, CredentialFP: item.CredentialFP,
		InfoHash: item.InfoHash, ItemID: item.ItemID, QueueID: item.ItemID,
		OnAccount: item.OnAccount, Configured: item.Configured,
	})
}

func (a *App) keepReconcile() *runner.Reconcile {
	s := a.debrid
	return &runner.Reconcile{Removals: s.RecoverKeepRemovals, Evidence: match.ReconcileSources{
		Configured: s.KeepAccountConfigured, Observe: s.ObserveKeepAccounts,
		Lookup: s.LookupKeepItem, Claim: s.ReadKeepClaim, Clock: a.keepRunner.Store.DatabaseTime,
	}.Pass}
}

func (a *App) startKeep(ctx context.Context, start func(func())) {
	if a.keepRunner.Store != nil {
		start(func() { a.keepRunner.Run(ctx) })
	}
}
