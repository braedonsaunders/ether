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
// canonical library rules read, advances the epoch and takes the marks owed
// away in one transaction.
func (a *App) publishPolicyConfig(ctx context.Context, owed ...string) error {
	return viewerpolicy.PublishConfig(store.WithPersonSave(ctx), a.db, a.policyConfigInputs(), owed...)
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

const (
	// libraryRulesRetry is how long after a refused note of a library's rules the next
	// is tried.
	libraryRulesRetry = 5 * time.Second
	// libraryRulesPatience is how long whoever saves them waits for the note. The rules
	// themselves are saved and in use by then.
	libraryRulesPatience = time.Second
)

// publishLibraryRules notes that the rules of a library have changed (what was remembered
// for viewers is used until then), and gives every viewer's plugin shelves the new rules
// (they are judged row by row until then). Both wait for a busy database as a save does, up
// to half a minute each, and a note that is refused is tried again until it is taken: all
// behind the answer to whoever saved. A note that a stop cuts off is made by the next start,
// which finds the marks owed that were saved with the rules.
func (a *App) publishLibraryRules(owed []string) {
	done := make(chan struct{})
	if !a.workers.Start(originated("library rules note", func(ctx context.Context) {
		defer close(done)
		a.libraryRulesMu.Lock()
		defer a.libraryRulesMu.Unlock()
		// The rules are read anew each time: the last note has the last rules.
		for {
			err := a.publishPolicyConfig(ctx, owed...)
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				break
			}
			if a.log != nil {
				a.log.Error("libraries: publish policy config", "err", err)
			}
			if a.libraryRulesPause != nil {
				a.libraryRulesPause()
			} else {
				schedule.Wait(ctx, time.Now, libraryRulesRetry)
			}
		}
		a.republishPluginShelfPolicies(ctx)
	})) {
		return
	}
	select {
	case <-done:
	case <-time.After(libraryRulesPatience):
	}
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
