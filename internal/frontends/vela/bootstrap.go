package vela

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
)

// Keep wire grants comfortably inside the row cursor (10m), row visit (15m)
// and receipt (30m) lifetimes. Lazy eviction needs no idle worker.
const bootstrapAttempts = 3

// bootstrapChangedError is private: clients only see the bounded retry contract.
type bootstrapChangedError struct{}

func (*bootstrapChangedError) Error() string { return "bootstrap changed during assembly" }

const bootstrapTTL = 2 * time.Minute
const bootstrapBytes = 8 << 20

type bootstrapEntry struct {
	ready     chan struct{}
	revision  frontend.HomeRevision
	freshness frontend.PageFreshness
	expires   time.Time
	until     time.Time
	checks    responseexpiry.Checks
	payload   json.RawMessage
	rows      []frontend.RowViewPageRequest
	previous  *bootstrapEntry
}

func (i *instance) bootstrapEntryLive(entry *bootstrapEntry) bool {
	return time.Now().Before(entry.expires) && responseexpiry.Valid(entry.until, i.host.BrowseClock())
}

type bootstrapDeadlineKey struct{}
type bootstrapDeadline struct {
	expires time.Time
	rows    []frontend.RowViewPageRequest
	visits  map[string]time.Time
	partial bool
}

func markBootstrapPartial(ctx context.Context) {
	if lease, ok := ctx.Value(bootstrapDeadlineKey{}).(*bootstrapDeadline); ok {
		lease.partial = true
	}
}

func logDroppedHomeRow(r *http.Request, rowID, stage string, err error) {
	markBootstrapPartial(r.Context())
	// Source errors can contain provider URLs and credentials.
	slog.WarnContext(r.Context(), "Vela row omitted", "row", rowID, "stage", stage, "error_class", fmt.Sprintf("%T", err))
}

func noteBootstrapDeadline(r *http.Request, expiry time.Time) {
	if lease, ok := r.Context().Value(bootstrapDeadlineKey{}).(*bootstrapDeadline); ok && !expiry.IsZero() && expiry.Before(lease.expires) {
		lease.expires = expiry
	}
}

func noteBootstrapRow(r *http.Request, req frontend.RowViewPageRequest) {
	if lease, ok := r.Context().Value(bootstrapDeadlineKey{}).(*bootstrapDeadline); ok {
		for n := len(lease.rows) - 1; n >= 0; n-- {
			previous := &lease.rows[n]
			if previous.ID != req.ID {
				continue
			}
			previousEnd, end := previous.Offset+previous.Limit, req.Offset+req.Limit
			start := min(previous.Offset, req.Offset)
			limit := max(previousEnd, end) - start
			if req.Offset <= previousEnd && previous.Offset <= end && limit <= 100 {
				previous.Offset, previous.Limit = start, limit
				return
			}
			break
		}
		lease.rows = append(lease.rows, req)
	}
}

func (i *instance) validateBootstrapRows(ctx context.Context, rows []frontend.RowViewPageRequest, expires time.Time) error {
	if source, ok := i.host.Experience.(frontend.RowViewValidator); ok {
		// Each validation batch can carry one page per visit. Group any
		// backfill pages that could not fit the first request separately.
		var batches [][]frontend.RowViewPageRequest
		next := map[string]int{}
		for _, req := range rows {
			n := next[req.ID]
			for n < len(batches) && len(batches[n]) >= 100 {
				n++
			}
			if n == len(batches) {
				batches = append(batches, nil)
			}
			batches[n] = append(batches[n], req)
			next[req.ID] = n + 1
		}
		for _, batch := range batches {
			if err := source.ValidateRowViews(ctx, batch); err != nil {
				if errors.Is(err, frontend.ErrNotFound) {
					return frontend.ErrRowViewStale
				}
				return err
			}
		}
	}
	if !time.Now().Before(expires) {
		return frontend.ErrRowViewStale
	}
	return nil
}

type homeRevisionSource interface {
	HomeRevision(context.Context, *frontend.Viewer) (frontend.HomeRevision, bool, error)
}

func (i *instance) viewerSpoilerFree(ctx context.Context, v *frontend.Viewer) (bool, error) {
	if i.host.LiveEvents == nil || v == nil {
		return false, nil
	}
	sf, err := i.host.LiveEvents.SpoilerFree(ctx, v)
	if errors.Is(err, frontend.ErrNotAvailable) {
		return false, nil
	}
	return sf, err
}

// Keep each read phase internally consistent while allowing the final phase
// to see publications that happened after assembly started.
func bootstrapReadContext(ctx context.Context) context.Context {
	return frontend.WithFreshRequestMemo(reqmemo.WithPageSnapshot(reqmemo.With(ctx)))
}

func (i *instance) bootstrap(w http.ResponseWriter, r *http.Request) {
	if local, ok := i.host.Experience.(interface {
		NoProviderWait(context.Context) context.Context
	}); ok {
		r = r.WithContext(local.NoProviderWait(r.Context()))
	}
	source, hasRevision := i.host.Experience.(homeRevisionSource)
	refresh := false
	joined := false
	request := r
	for attempt := 0; attempt < bootstrapAttempts && request.Context().Err() == nil; attempt++ {
		// A rejected visit's authorization and catalogue reads must not
		// survive into the replacement visit.
		ctx := bootstrapReadContext(request.Context())
		r := request.WithContext(ctx)
		v, token, err := i.viewer(r)
		if err != nil {
			fail(w, err, r)
			return
		}
		plexHomeSwitchAllowed := i.plexHomeSwitchAllowed(v)
		live := i.liveTVAvailable(r.Context(), v)
		r = r.WithContext(context.WithValue(r.Context(), liveTVCapabilityKey{}, live))
		downloads := i.downloadsFeature(r.Context(), v)
		r = r.WithContext(context.WithValue(r.Context(), downloadCapabilityKey{}, downloads))
		dev := requestDevice(r)
		avatar := i.viewerAvatar(r, v, token, dev)
		spoilerFree, err := i.viewerSpoilerFree(r.Context(), v)
		if err != nil {
			if retryBootstrap(err) {
				refresh = true
				continue
			}
			fail(w, err, r)
			return
		}
		freshness := i.bootstrapFreshness()
		screensGeneration := i.screensGeneration()
		// Credentials scope the image grants and cursor scope includes the complete
		// viewer policy. Do not reuse wire responses between refresh families/devices,
		// certificate-region preferences, or viewer spoiler-free preferences.
		scope := hashJSON([]any{v, v.DefaultVelaSkinID, dev, token, avatar, spoilerFree, downloads, live, plexHomeSwitchAllowed, r.URL.RequestURI(), i.appearanceDocument().etag, i.livePreviewMode(), i.trailerPlaybackMode(), i.liveEventsAvailable(), i.extrasAvailable(), i.extraPlaybackAvailable(), i.previewAvailable(), i.themeAvailable(), i.capabilitiesRevision(), i.signInMethods(), i.preferredRatingRegions(r), screensGeneration, i.resumeRevision(), screenClient(r), frontend.ScreenPreviewFrom(r.Context())})
		var before frontend.HomeRevision
		cacheable := false
		if hasRevision {
			before, cacheable, err = source.HomeRevision(r.Context(), v)
			if retryBootstrap(err) {
				refresh = true
				continue
			}
			if err != nil {
				fail(w, err, r)
				return
			}
		}
		var fallback *bootstrapEntry
		var pending *bootstrapEntry
		if cacheable {
			i.bootstrapMu.Lock()
			entry := i.bootstraps[scope]
			if entry != nil && entry.payload == nil {
				i.bootstrapMu.Unlock()
				select {
				case <-entry.ready:
				case <-r.Context().Done():
					return
				}
				// Joining an in-flight response does not consume an assembly attempt.
				// Bound repeated joins in case another request keeps replacing it.
				if !joined {
					attempt--
				}
				joined = true
				continue
			}
			if entry != nil && i.bootstrapEntryLive(entry) && entry.revision == before && entry.freshness == freshness {
				i.bootstrapMu.Unlock()
				// The wire cache can outlive a replaced snapshot even when the
				// viewer revision and grant deadlines still match.
				err := i.validateBootstrapRows(r.Context(), entry.rows, entry.expires)
				if err == nil && i.bootstrapEntryLive(entry) && entry.checks.Valid(r.Context()) {
					varyLanguage(w)
					cacheWithRevision(w, r, entry.payload, before.Viewer)
					return
				}
				if err != nil && !retryBootstrap(err) {
					fail(w, err, r)
					return
				}
				i.bootstrapMu.Lock()
				if i.bootstraps[scope] != entry {
					i.bootstrapMu.Unlock()
					continue
				}
				delete(i.bootstraps, scope)
				refresh = true
			}
			// Preserve the last complete visit through a replacement attempt.
			// Only layout and listing changes can fall back. All access and
			// publication inputs still have to match the current request.
			if entry != nil && entry.payload != nil && i.bootstraps[scope] == entry &&
				i.bootstrapEntryLive(entry) && entry.revision.Policy == before.Policy && sameBootstrapAccess(entry.freshness, freshness) {
				fallback = entry
			}
			if entry != nil && !responseexpiry.Valid(entry.until, i.host.BrowseClock()) {
				refresh = true
			}
			if i.bootstraps == nil {
				i.bootstraps = make(map[string]*bootstrapEntry)
			}
			total := 0
			for key, old := range i.bootstraps {
				if old.payload != nil && !i.bootstrapEntryLive(old) {
					delete(i.bootstraps, key)
					continue
				}
				total += old.bytes()
			}
			// Admission bounds both pending builders and retained responses. A full
			// cache does not block other viewers or start background work.
			if (len(i.bootstraps) < 32 || i.bootstraps[scope] != nil) && total <= bootstrapBytes {
				pending = &bootstrapEntry{ready: make(chan struct{}), revision: before, freshness: freshness, expires: time.Now().Add(bootstrapTTL), previous: fallback}
				i.bootstraps[scope] = pending
			} else {
				delete(i.bootstraps, scope)
			}
			i.bootstrapMu.Unlock()
		}
		lease := &bootstrapDeadline{expires: time.Now().Add(bootstrapTTL)}
		buildCtx, expiry, temporalCacheable := i.host.TrackBrowseExpiry(r.Context())
		var pendingWork atomic.Bool
		buildCtx = frontend.WithHomeSourceReporter(buildCtx, i.host.ReportHomeSourceFailure)
		buildCtx = frontend.WithHomeWorkPending(buildCtx, func() { pendingWork.Store(true) })
		buildRequest := r.WithContext(context.WithValue(buildCtx, bootstrapDeadlineKey{}, lease))
		if cacheable {
			if source, ok := i.host.Experience.(interface {
				BeginBootstrapRead(context.Context, *frontend.Viewer, frontend.HomeRevision) context.Context
			}); ok {
				buildRequest = buildRequest.WithContext(source.BeginBootstrapRead(buildRequest.Context(), v, before))
			}
		}
		out, buildErr := i.buildBootstrap(buildRequest, v, token, avatar, spoilerFree, refresh, plexHomeSwitchAllowed)
		var payload json.RawMessage
		if buildErr == nil {
			payload, buildErr = json.Marshal(out)
		}
		// Playhead writes and ranking refreshes can race with assembly.
		// If the listing and policy still match, serve the valid visit
		// without caching it under a revision it may not reflect.
		revisionMoved := false
		refreshRows := retryBootstrap(buildErr)
		// A visit that reported pending Home work (a Live TV guide still
		// warming, a source still filling) is served but never retained.
		lease.partial = lease.partial || pendingWork.Load() || expiry.Partial()
		// changed names what made an attempt stale. It is only logged.
		changed := ""
		if refreshRows {
			changed = "assembly"
		}
		// Validate with fresh request reads, independent from assembly and
		// previous attempts. Share those reads across the revision and rows.
		finalCtx := bootstrapReadContext(request.Context())
		if buildErr == nil && cacheable {
			after, available, revisionErr := source.HomeRevision(finalCtx, v)
			afterSpoilerFree, sfErr := i.viewerSpoilerFree(finalCtx, v)
			switch {
			case revisionErr != nil:
				buildErr = revisionErr
			case sfErr != nil:
				buildErr = sfErr
			case !available:
				buildErr, changed = frontend.ErrRowViewStale, "home_unavailable"
			case freshness != i.bootstrapFreshness():
				buildErr, changed = frontend.ErrRowViewStale, "settings"
			case screensGeneration != i.screensGeneration():
				buildErr, changed = frontend.ErrRowViewStale, "screens"
			case afterSpoilerFree != spoilerFree:
				buildErr, changed = frontend.ErrRowViewStale, "spoiler_free"
			case i.plexHomeSwitchAllowed(v) != plexHomeSwitchAllowed:
				buildErr, changed = frontend.ErrRowViewStale, "plex_home_switch"
			case before != after:
				// The work a partial visit reported pending lands while it
				// is assembled: a warming Live TV guide fills On Now, and the
				// check its read started moves the Home rows evidence. That is
				// the change the visit already declared, not a new one. Its
				// rows are validated against current policy below, so serve
				// it uncached instead of assembling the whole Home again.
				sameViewer := before.Listing != "" && before.Policy == after.Policy
				revisionMoved = sameViewer && (before.Listing == after.Listing ||
					lease.partial && before.ViewerListing() == after.ViewerListing())
				if !revisionMoved {
					buildErr, changed = frontend.ErrRowViewStale, "home_rows"
					if before.Policy != after.Policy {
						changed = "policy"
					} else if before.ViewerListing() != after.ViewerListing() {
						changed = "viewer_listing"
					}
				}
			}
		}
		if buildErr == nil {
			buildErr = i.validateBootstrapRows(finalCtx, lease.rows, lease.expires)
			refreshRows = retryBootstrap(buildErr)
			if refreshRows {
				changed = "rows"
			}
		}
		until, checks := expiry.Until(), expiry.DeliveryChecks()
		if buildErr == nil && temporalCacheable && (!responseexpiry.Valid(until, i.host.BrowseClock()) || !checks.Valid(finalCtx)) {
			buildErr = frontend.ErrRowViewStale
			refreshRows = true
			changed = "deadline"
		}
		if pending != nil {
			i.bootstrapMu.Lock()
			total := len(payload)
			for key, old := range i.bootstraps {
				if key != scope {
					total += old.bytes()
				}
			}
			if buildErr == nil && temporalCacheable && !lease.partial && !revisionMoved && total <= bootstrapBytes {
				pending.payload = payload
				pending.expires = lease.expires
				pending.until = until
				pending.checks = checks
				pending.rows = lease.rows
			} else if retryBootstrap(buildErr) && fallback != nil && i.bootstrapEntryLive(fallback) {
				i.bootstraps[scope] = fallback
			} else {
				delete(i.bootstraps, scope)
			}
			pending.previous = nil
			close(pending.ready)
			i.bootstrapMu.Unlock()
		}
		if retryBootstrap(buildErr) {
			slog.DebugContext(request.Context(), "Vela bootstrap changed while loading", "attempt", attempt+1, "changed", changed, "partial", lease.partial)
			if attempt+1 == bootstrapAttempts && fallback != nil && i.bootstrapEntryLive(fallback) && fallback.checks.Valid(finalCtx) &&
				i.validateBootstrapRows(finalCtx, fallback.rows, fallback.expires) == nil {
				ctx := bootstrapReadContext(request.Context())
				currentViewer, currentToken, authErr := i.viewer(request.WithContext(ctx))
				current, available, err := source.HomeRevision(ctx, v)
				sf, sfErr := i.viewerSpoilerFree(ctx, v)
				if authErr == nil && currentToken == token && hashJSON(currentViewer) == hashJSON(v) && currentViewer.DefaultVelaSkinID == v.DefaultVelaSkinID &&
					err == nil && sfErr == nil && available && current.Policy == fallback.revision.Policy &&
					sf == spoilerFree && i.plexHomeSwitchAllowed(v) == plexHomeSwitchAllowed &&
					screensGeneration == i.screensGeneration() && sameBootstrapAccess(fallback.freshness, i.bootstrapFreshness()) {
					varyLanguage(w)
					cacheWithRevision(w, r, fallback.payload, fallback.revision.Viewer)
					return
				}
			}
			refresh = refresh || refreshRows
			continue
		}
		if buildErr != nil {
			fail(w, buildErr, r)
			return
		}
		varyLanguage(w)
		// A partial visit is never retained above, but it still carries its
		// content ETag. The tag hashes the exact payload, so a 304 only
		// confirms bytes the client already holds, and a viewer change such as
		// a new avatar still changes it. Preference changes also invalidate
		// bootstrap when the affected title was only on a library row and the
		// Home payload is otherwise identical.
		cacheWithRevision(w, r, payload, before.Viewer)
		return
	}
	if err := request.Context().Err(); err != nil {
		fail(w, err, request)
		return
	}
	fail(w, &bootstrapChangedError{}, r)
}

func (e *bootstrapEntry) bytes() int {
	if e.previous != nil {
		return len(e.previous.payload)
	}
	return len(e.payload)
}

func sameBootstrapAccess(a, b frontend.PageFreshness) bool {
	a.Layout, b.Layout = 0, 0
	return a == b
}

func retryBootstrap(err error) bool {
	return errors.Is(err, frontend.ErrRowViewStale) || errors.Is(err, frontend.ErrLiveGuideStale)
}

// Catalogue enrichment and plugin item sync refresh on the TTL. Libraries and
// Screens already track plugin Home structure. Policy revocations
// use HomeRevision.Policy; owner settings, grant rotations and library changes
// are hard inputs even when they do not write the shared policy epoch.
func (i *instance) bootstrapFreshness() frontend.PageFreshness {
	if i.host.PageFreshness == nil {
		return frontend.PageFreshness{}
	}
	f := i.host.PageFreshness()
	return frontend.PageFreshness{Availability: f.Availability, Config: f.Config, Layout: f.Layout, Grants: f.Grants, Accounts: f.Accounts, Safety: f.Safety, Libraries: f.Libraries, Images: f.Images, Screens: f.Screens}
}
