package newznab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/vault"
)

// errNotNZB marks an answer that came whole and is no NZB.
var errNotNZB = errors.New("not an NZB")

// KeepMayFetch reports whether Keep may download r's NZB at all: from an
// indexer Ether asks itself, as it is configured now.
func (m *Manager) KeepMayFetch(r core.Release) bool {
	cl, r, ok := m.indexerUsenetRelease(r)
	return ok && cl.keepGrabSource(r)
}

// KeepPrivate reports whether r counts as private: its indexer is not a public
// site, as when its NZB is stored.
func (m *Manager) KeepPrivate(ctx context.Context, r core.Release) bool {
	cl, _, ok := m.indexerUsenetRelease(r)
	return ok && (cl.publicIndexer == nil || !cl.publicIndexer(ctx, cl.Config()))
}

// KeepNames is the indexer r comes from and every name its receipts go by
// there; "" for a release Keep may not download.
func (m *Manager) KeepNames(r core.Release) (indexerID string, names []string) {
	cl, r, ok := m.indexerUsenetRelease(r)
	if !ok || !cl.keepGrabSource(r) {
		return "", nil
	}
	return cl.indexerID(), cl.nzbNames(r)
}

// StoredNZB is the key of r's NZB in the vault, "" when it is not there or
// cannot be used. It asks no indexer.
func (m *Manager) StoredNZB(ctx context.Context, r core.Release) (vault.Key, error) {
	if key := vault.KeyOf(r); key != "" || m.opts.Vault == nil {
		return key, nil
	}
	cl, r, ok := m.indexerUsenetRelease(r)
	if !ok {
		return "", nil
	}
	aliases := cl.releaseAliases(r, cl.legacyNZBIDs(nzbReleaseIDs(r)))
	if known, ok := m.opts.Vault.(vault.AliasOutcomes); ok {
		k, found, err := known.ByAliases(ctx, aliases)
		if err != nil || !found || k.State != vault.OutcomeLive || k.DeadHere {
			return "", err
		}
		return k.Key, nil
	}
	for _, a := range aliases {
		if key, found, err := m.opts.Vault.ByAlias(ctx, a.Indexer, a.ID); err != nil || found {
			return key, err
		}
	}
	return "", nil
}

// FetchForKeep downloads r's NZB into the vault. ctx carries the receipt
// (core.WithKeepGrab) in a Keep lane.
func (m *Manager) FetchForKeep(ctx context.Context, r core.Release) (vault.Key, error) {
	if !m.KeepMayFetch(r) {
		return "", fmt.Errorf("newznab: Keep downloads nothing from this source: %w", core.ErrNotAvailable)
	}
	body, err := m.FetchNZB(ctx, r)
	if err != nil {
		return "", err
	}
	key, err := m.StoredNZB(ctx, r)
	if err != nil || key != "" {
		return key, err
	}
	// The download is spent: store it before it is lost.
	cl, r, ok := m.indexerUsenetRelease(r)
	if !ok {
		return "", vault.ErrPayloadMissing
	}
	if err := cl.keepNZB(keepGrabContext(ctx), r, body); err != nil {
		return "", err
	}
	if key, err = m.StoredNZB(ctx, r); err == nil && key == "" {
		err = vault.ErrPayloadMissing
	}
	return key, err
}

// KeepFetchEnd is what err of FetchForKeep says of the release. sent: the
// request left, by its own receipt. until is when it may be asked for again,
// zero when that is not known.
func (m *Manager) KeepFetchEnd(err error, sent bool) (end core.KeepFetchEnd, until time.Time) {
	var share *core.KeepShareError
	var policy *core.KeepPolicyError
	var refusal *GrabRefusal
	var api *APIError
	until = core.SourceRetryAt(err)
	if errors.As(err, &refusal) {
		until = refusal.RetryAt
	}
	auth := errors.Is(err, core.ErrSourceAuth) || errors.As(err, &api) && (api.HTTPStatus == http.StatusUnauthorized || api.HTTPStatus == http.StatusForbidden)
	switch {
	case err == nil:
		return core.KeepFetchSaved, time.Time{}
	case errors.Is(err, nzb.ErrTooManyMissingPieces):
		return core.KeepFetchIncomplete, time.Time{}
	case errors.Is(err, core.ErrNotMediaFile): // before the rejection it is stored as
		return core.KeepFetchUnusable, time.Time{}
	case errors.Is(err, core.ErrReleaseRejected), errors.Is(err, vault.ErrDead):
		return core.KeepFetchIncomplete, time.Time{}
	case errors.As(err, &share):
		return core.KeepFetchDay, share.Until
	case errors.As(err, &policy):
		return core.KeepFetchNever, time.Time{}
	case sent && (auth || refusal != nil):
		return core.KeepFetchOnceMore, until
	case !sent:
		// Not known, switched off, removed by the owner, or not for Keep.
		if refusal == nil && (errors.Is(err, core.ErrForegroundOnly) || errors.Is(err, core.ErrNotAvailable) || errors.Is(err, vault.ErrNotFound)) {
			return core.KeepFetchNever, time.Time{}
		}
		return core.KeepFetchLater, until
	case !until.IsZero() || errors.Is(err, core.ErrBudgetExhausted):
		return core.KeepFetchLater, until
	case api != nil && api.HTTPStatus < http.StatusInternalServerError, errors.Is(err, errNotNZB):
		return core.KeepFetchRefused, time.Time{}
	}
	// Also a server error: whoever sent it, the indexer behind may have
	// counted the download.
	return core.KeepFetchUnclear, time.Time{}
}
