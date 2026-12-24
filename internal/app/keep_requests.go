package app

import (
	"context"
	"database/sql"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/keep"
)

// keptRequestsKnown reports whether every live server knows what people ask for.
func (a *App) keptRequestsKnown(ctx context.Context) (bool, error) {
	return a.keepKnown(ctx, keep.RequestStep)
}

// maySeeStored reports whether the restrictions of a viewer let them see a title, by what
// is stored of both, and whether some library that shows it is open to them. Whether it
// can be played or is out at home already has no part in it: people ask for what is not
// there yet. core.ErrNotFound for a title the catalogue does not have.
func (a *App) maySeeStored(ctx context.Context, viewer int64, key core.RatingKey) (bool, error) {
	u, err := a.users.PolicyUser(ctx, viewer)
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, core.ErrUnauthorized) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	t, err := a.catalog.CachedTitle(ctx, key)
	if err != nil {
		return false, err
	}
	if t == nil || t.Key != key {
		return false, core.ErrNotFound
	}
	ctx = core.WithDetailCollectionPolicy(ctx)
	if !(surfaceViewerPolicy{app: a}).ScheduledAllowedInContext(ctx, u, t) {
		return false, nil
	}
	return !frontend.LibraryRestricted(u) || a.discoveryPersonal.LibraryAllowed(ctx, u, []core.Title{*t})[t.Key], nil
}
