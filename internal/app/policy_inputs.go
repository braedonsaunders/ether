package app

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/schedule"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
)

// publishPolicyConfig is the config store's policy bump: it records what the
// canonical library rules read and advances the epoch in one transaction.
func (a *App) publishPolicyConfig() error {
	return viewerpolicy.PublishConfig(store.WithPersonSave(context.Background()), a.db, a.policyConfigInputs())
}

// policyTx publishes a change of the settings with the settings themselves. Whoever
// saves them waits for a busy database, and nobody else does.
func (a *App) policyTx() config.PolicyTx {
	return config.PolicyTx{Begin: func(ctx context.Context, wait time.Duration) (*sql.Tx, error) {
		return a.db.BeginTx(store.WithPersonSaveWait(ctx, wait), nil)
	}, Publish: func(ctx context.Context, tx *sql.Tx) error {
		return viewerpolicy.PublishConfigTx(ctx, a.db, tx, a.policyConfigInputs())
	}}
}

// libraryRulesRetry is how long after a refused note of a library's rules the next is
// tried.
var libraryRulesRetry = 5 * time.Second

// publishLibraryRules notes that the rules of a library have changed. They are saved
// already, so a note that the database refuses is tried again until it is taken: what
// was remembered for viewers is used until then.
func (a *App) publishLibraryRules() {
	err := a.publishPolicyConfig()
	if err == nil {
		return
	}
	if a.log != nil {
		a.log.Error("libraries: publish policy config", "err", err)
	}
	if !a.libraryRulesOwed.CompareAndSwap(false, true) {
		return
	}
	a.workers.Start(originated("library rules note", func(ctx context.Context) {
		if schedule.Wait(ctx, time.Now, libraryRulesRetry) {
			// Before the rules are read: a change after that needs a note of its own.
			a.libraryRulesOwed.Store(false)
			a.publishLibraryRules()
		}
	}))
}

func (a *App) policyConfigInputs() viewerpolicy.Inputs {
	in := viewerpolicy.Inputs{}
	var pol catalog.LibraryPolicies
	if a.catalog != nil {
		pol = a.catalog.LibraryPolicies()
	} else {
		pol = a.loadLibraryPolicies(context.Background())
	}
	viewerpolicy.RulesInputs(in, pol.MovieRules)
	viewerpolicy.RulesInputs(in, pol.ShowRules)
	return in
}

// rebuildPolicyInputs replaces the viewer-policy inputs from durable state at
// startup, once the catalogue has installed its rules. The policy lease
// keeps a local publication out; a remote one changes the shared version,
// and then the config rows are left for that node's publication to extend.
func (a *App) rebuildPolicyInputs(ctx context.Context) error {
	release, err := a.cfg.AcquirePolicy(ctx)
	if err != nil {
		return err
	}
	defer release()
	cfg := a.cfg.Get().Catalog
	global, installed := a.catalog.PolicyInputs(cfg)
	clustered, version := a.cfg.Clustered(), a.cfg.SharedVersion()
	config := viewerpolicy.Rebuild{Source: viewerpolicy.SourceConfig}
	if installed {
		config.Read = func(ctx context.Context, tx *sql.Tx) (viewerpolicy.Inputs, error) {
			if clustered {
				if err := viewerpolicy.CheckSharedConfigVersion(ctx, tx, version); err != nil {
					return nil, err
				}
			}
			return global, nil
		}
	}
	err = viewerpolicy.RebuildInputs(ctx, a.db, config,
		viewerpolicy.Rebuild{Source: viewerpolicy.SourceSafety, Read: safety.ReadPolicyInputs},
		viewerpolicy.Rebuild{Source: viewerpolicy.SourceRules, Read: catalog.ReadViewerRulesInputs})
	if errors.Is(err, viewerpolicy.ErrChanged) {
		// Another node published settings meanwhile; its rows stand and the
		// conservative seed stays until the next start.
		return nil
	}
	return err
}
