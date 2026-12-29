package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/notify"
	"github.com/braedonsaunders/ether/internal/textclip"
)

// keptRequestsKnown reports whether every live server knows what people ask for.
func (a *App) keptRequestsKnown(ctx context.Context) (bool, error) {
	return a.keepKnown(ctx, keep.SchemaStep)
}

// viewerActive reports whether a viewer is not switched off. Of one who is gone the
// reading of their watchlist says so (keep.ErrListGone).
func (a *App) viewerActive(ctx context.Context, viewer int64) (bool, error) {
	_, err := a.users.PolicyUser(ctx, viewer)
	if errors.Is(err, core.ErrUnauthorized) {
		return false, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return err == nil, err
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
	ctx = core.WithUnreleased(ctx)
	if !(surfaceViewerPolicy{app: a}).ScheduledAllowedInContext(ctx, u, t) {
		return false, nil
	}
	return !frontend.LibraryRestricted(u) || a.discoveryPersonal.LibraryAllowed(ctx, u, []core.Title{*t})[t.Key], nil
}

// tellAskers tells each viewer who has alerts switched on, once, that a title they asked
// for is there or was refused.
func (a *App) tellAskers(ctx context.Context, push *notify.ViewerPush) error {
	if a.keepRunner.Store == nil || !a.keepOn() {
		return nil
	}
	return a.keepRunner.Store.TellAskers(ctx, func(ctx context.Context, viewer int64, q keep.OwnRequest) error {
		t, err := a.askedTitle(ctx, viewer, q.Title)
		if err != nil || t == nil {
			return err
		}
		now := time.Now()
		return push.Deliver(ctx, viewer, fmt.Sprintf("kept-request:%s:%d", q.Title, now.UnixMilli()), askerEvent(q, *t, now))
	})
}

// askedTitle is a title that a viewer asked for, nil if there is none or they may not see
// it any more.
func (a *App) askedTitle(ctx context.Context, viewer int64, key core.RatingKey) (*core.Title, error) {
	may, err := a.maySeeStored(ctx, viewer, key)
	if errors.Is(err, core.ErrNotFound) || err == nil && !may {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return a.catalog.CachedTitle(ctx, key)
}

// askerEvent is what a viewer is told of their request.
func askerEvent(q keep.OwnRequest, t core.Title, at time.Time) notify.Event {
	e := notify.Event{Kind: "viewer.request", At: at, Title: keptName(keep.AlertTitle{Key: t.Key}, map[core.RatingKey]core.Title{t.Key: t}), Message: "You asked for it, and it is there now."}
	if q.State == keep.RequestDeclined {
		if e.Message = "You asked for it, and the answer is no."; q.Word != "" {
			e.Message += "\n" + textclip.Runes(q.Word, keep.MaxRequestWord)
		}
	}
	return e
}

// ownRequests are the latest requests of a viewer, of titles that they may see.
func (a *App) ownRequests(ctx context.Context, viewer int64) (out []admin.OwnRequest, err error) {
	if a.keepRunner.Store == nil {
		return nil, nil
	}
	asked, err := a.keepRunner.Store.OwnRequests(ctx, viewer, 50)
	if err != nil {
		return nil, err
	}
	for _, q := range asked {
		t, err := a.askedTitle(ctx, viewer, q.Title)
		if err != nil {
			return nil, err
		}
		if t != nil {
			out = append(out, admin.OwnRequest{OwnRequest: q, Name: t.Title, Year: t.Year})
		}
	}
	return out, nil
}
