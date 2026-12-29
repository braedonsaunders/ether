package app

import (
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// saveValidated applies mutate to the current settings, runs the same
// validation as an owner's config save and saves the result. Update applies
// mutate again to settings another node changed meanwhile, so mutate must
// only edit its argument. A name of a quality profile that comes or goes is settled
// in the same write (admin.ProfileNames), and what is kept follows it at once.
func (a *App) saveValidated(mutate func(*config.Config) error) error {
	names := admin.ProfileNames{Store: a.keepRunner.Store}
	err := names.Save(func(counts *admin.ProfileCounts) error {
		return a.trySaveValidated(counts, mutate)
	})
	if words := admin.ProfileRefusal(err); words != "" {
		return fmt.Errorf("%w: %s", resolver.ErrImportRejected, words)
	}
	if err != nil {
		return err
	}
	if err := names.Follow(a.cfg.Read()); err != nil {
		a.log.Warn("settings: kept titles get their new profile later", "err", err)
	}
	return nil
}

func (a *App) trySaveValidated(counts *admin.ProfileCounts, mutate func(*config.Config) error) error {
	edit := func(c *config.Config) ([]admin.FieldError, error) {
		prev := *c
		prev.Quality.Profiles, prev.Quality.FormerProfiles = slices.Clone(c.Quality.Profiles), slices.Clone(c.Quality.FormerProfiles)
		if err := mutate(c); err != nil {
			return nil, err
		}
		config.AssignRuleIDs(&c.Quality)
		return counts.Settle(c, prev)
	}
	next := a.cfg.Clone()
	errs, err := edit(&next)
	if err != nil {
		return err
	}
	if errs := append(append(errs, admin.ValidateConfig(next)...), a.validateExtra(next)...); len(errs) > 0 {
		msgs := make([]string, 0, len(errs))
		for _, e := range errs {
			msgs = append(msgs, e.Field+" "+e.Message)
		}
		return fmt.Errorf("%w: %s", resolver.ErrImportRejected, strings.Join(msgs, "; "))
	}
	return a.cfg.Update(func(c *config.Config) error {
		errs, err := edit(c)
		if err == nil && len(errs) > 0 {
			err = fmt.Errorf("%w: %s %s", resolver.ErrImportRejected, errs[0].Field, errs[0].Message)
		}
		return err
	})
}
