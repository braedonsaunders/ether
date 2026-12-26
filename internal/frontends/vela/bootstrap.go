package vela

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

// Keep wire grants comfortably inside the row cursor (10m), row visit (15m)
// and receipt (30m) lifetimes. Lazy eviction needs no idle worker.
const bootstrapAttempts = 3

// bootstrapChangedError is private: clients only see the bounded retry contract.
type bootstrapChangedError struct{}

func (*bootstrapChangedError) Error() string { return "bootstrap changed during assembly" }

// liveRowsWait is how long a page waits at most to know its live rows before it is built.
// That takes some hundredths of a second, and without it the page is built twice.
const liveRowsWait = time.Second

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
	// plain holds the rows whose titles can be checked again and whose own
	// name tells of none; heroes is what the banner was picked from.
	plain  map[string]bool
	heroes map[string]heroSource
}

// rowTellsTitle reports whether a row's name can tell of a title that is not on
// it, such as "Because You Watched ...", or was written by an AI model.
func rowTellsTitle(view frontend.RowView) bool {
	switch view.Kind {
	case "because-you-watched", "taste-bridge", "finish-the-franchise", "llm":
		return true
	}
	if strings.Contains(view.Key, "llm.") {
		return true
	}
	for part := range strings.SplitSeq(view.Key, ".") {
		if key, err := frontend.ParseRatingKey(part); err == nil && key != 0 {
			return true
		}
	}
	return false
}

func noteBootstrapPlainRow(r *http.Request, wireID string, view frontend.RowView) {
	lease, ok := r.Context().Value(bootstrapDeadlineKey{}).(*bootstrapDeadline)
	if !ok || view.Layout.Present.Surface != nil || rowTellsTitle(view) {
		return
	}
	if lease.plain == nil {
		lease.plain = make(map[string]bool)
	}
	lease.plain[wireID] = true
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
	// Each attempt that is thrown away names the input that moved, so a
	// bootstrap_changed answer says what kept changing.
	var stale []string
	// The last whole Home that was thrown away only because its content moved
	// on, and the scope of the last attempt.
	var moved *movedBootstrap
	var scope string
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
		i.awaitLiveRows(r.Context(), v)
		live := i.liveTVAvailable(r.Context(), v)
		r = r.WithContext(context.WithValue(r.Context(), liveTVCapabilityKey{}, live))
		downloads := i.downloadsFeature(r.Context(), v)
		r = r.WithContext(context.WithValue(r.Context(), downloadCapabilityKey{}, downloads))
		dev := requestDevice(r)
		avatar := i.viewerAvatar(r, v, token, dev)
		spoilerFree, err := i.viewerSpoilerFree(r.Context(), v)
		if err != nil {
			if retryBootstrap(err) {
				stale = append(stale, "spoiler-free")
				refresh = true
				continue
			}
			fail(w, err, r)
			return
		}
		freshness := i.bootstrapFreshness()
		screensGeneration := i.screensGeneration()
		access := bootstrapAccess{viewer: v, token: token, spoilerFree: spoilerFree, plexHomeSwitch: plexHomeSwitchAllowed, liveTV: live, screens: screensGeneration}
		// Credentials scope the image grants and cursor scope includes the complete
		// viewer policy. Do not reuse wire responses between refresh families/devices,
		// certificate-region preferences, or viewer spoiler-free preferences.
		scope = hashJSON([]any{v, v.DefaultVelaSkinID, dev, token, avatar, spoilerFree, downloads, live, plexHomeSwitchAllowed, r.URL.RequestURI(), i.appearanceDocument().etag, i.livePreviewMode(), i.trailerPlaybackMode(), i.liveEventsAvailable(), i.extrasAvailable(), i.extraPlaybackAvailable(), i.previewAvailable(), i.themeAvailable(), i.capabilitiesRevision(), i.signInMethods(), i.preferredRatingRegions(r), screensGeneration, i.resumeRevision(), screenClient(r), frontend.ScreenPreviewFrom(r.Context())})
		var before frontend.HomeRevision
		cacheable := false
		if hasRevision {
			before, cacheable, err = source.HomeRevision(r.Context(), v)
			if retryBootstrap(err) {
				stale = append(stale, "home-revision")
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
				hitCtx := r.Context()
				err := i.validateBootstrapRows(hitCtx, entry.rows, entry.expires)
				evidence := err == nil && i.bootstrapEntryLive(entry) && entry.checks.Valid(hitCtx)
				live := i.bootstrapEntryLive(entry)
				fresh := entry.freshness == i.bootstrapFreshness() && screensGeneration == i.screensGeneration()
				if evidence && live && fresh {
					perftrace.CacheHit(hitCtx)
					varyLanguage(w)
					cacheWithRevision(w, r, entry.payload, before.Viewer)
					return
				}
				slog.DebugContext(hitCtx, "Vela bootstrap cache revalidation missed",
					"rows_valid", err == nil, "entry_live", live, "evidence_valid", evidence, "freshness_matches", fresh)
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
			if entry != nil {
				slog.DebugContext(r.Context(), "Vela bootstrap cache entry replaced",
					"revision_matches", entry.revision == before, "freshness_matches", entry.freshness == freshness)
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
		// Playhead writes and ranking refreshes can race with assembly.
		// If the listing and policy still match, serve the valid visit
		// without caching it under a revision it may not reflect.
		revisionMoved := false
		// The Home is whole, but something moved while it was built. What it
		// was is asked before it goes out (movedBootstrapBody).
		inputsMoved := false
		publicationMoved := ""
		refreshRows := retryBootstrap(buildErr)
		reason := ""
		if refreshRows {
			reason = "assembly"
		}
		// Keep a visit that lacks only unfinished work until that work settles.
		// A row dropped on an error cannot be retained.
		dropped := lease.partial
		lease.partial = dropped || pendingWork.Load() || expiry.Partial()
		// Validate with fresh request reads, independent from assembly and
		// previous attempts. Share those reads across the revision and rows.
		finalCtx := bootstrapReadContext(request.Context())
		checkGrant := lease.partial && !dropped && r.Method == http.MethodGet
		if buildErr == nil && checkGrant {
			// A completion can land while final checks run. Recheck the grant
			// before validating a visit that may be delivered without caching.
			current, currentToken, err := i.resolveViewer(request.WithContext(frontend.WithQuietIdentity(finalCtx)))
			if finalCtx.Err() != nil {
				buildErr = finalCtx.Err()
			} else if err != nil {
				buildErr = err
			} else if currentToken != token || !reflect.DeepEqual(current, v) {
				buildErr, reason = frontend.ErrRowViewStale, "viewer-inputs"
			}
		}
		if buildErr == nil && cacheable {
			after, available, revisionErr := source.HomeRevision(finalCtx, v)
			afterSpoilerFree, sfErr := i.viewerSpoilerFree(finalCtx, v)
			if revisionErr != nil {
				buildErr = revisionErr
			} else if sfErr != nil {
				buildErr = sfErr
			} else if changed := bootstrapInputsChanged(available, freshness, i.bootstrapFreshness(), screensGeneration != i.screensGeneration(), afterSpoilerFree != spoilerFree, i.plexHomeSwitchAllowed(v) != plexHomeSwitchAllowed, i.liveTVAvailable(finalCtx, v) != live); changed != "" {
				buildErr, reason = frontend.ErrRowViewStale, changed
				inputsMoved = true
			} else if before != after {
				revisionMoved = before.Listing != "" && before.Listing == after.Listing && before.Policy == after.Policy
				if !revisionMoved {
					buildErr, reason = frontend.ErrRowViewStale, homeRevisionChange(before, after)
					inputsMoved = before.Listing != ""
				} else if before.Ranking != after.Ranking || before.Recommendations != after.Recommendations {
					publicationMoved = "recommendations"
				}
			}
		}
		if buildErr == nil {
			buildErr = i.validateBootstrapRows(finalCtx, lease.rows, lease.expires)
			refreshRows = retryBootstrap(buildErr)
			if refreshRows {
				reason, inputsMoved = "rows", true
			}
		}
		until, checks := expiry.Until(), expiry.DeliveryChecks()
		if buildErr == nil && temporalCacheable && !responseexpiry.Valid(until, i.host.BrowseClock()) {
			buildErr, reason = frontend.ErrRowViewStale, "expired"
			refreshRows = true
		} else if buildErr == nil && temporalCacheable && !checks.Valid(finalCtx) {
			buildErr, reason = frontend.ErrRowViewStale, "row-evidence"
			refreshRows = true
		}
		pendingPublication := false
		if lease.partial && !dropped {
			expiry.MarkPartial()
			checks = expiry.Checks()
			pendingPublication = frontend.HomeWorkEpochFor(buildCtx) != frontend.HomeWorkEpoch()
		}
		if buildErr == nil && checkGrant && (freshness != i.bootstrapFreshness() || screensGeneration != i.screensGeneration()) {
			buildErr, reason = frontend.ErrRowViewStale, "viewer-inputs"
			inputsMoved = true
		}
		var payload json.RawMessage
		if buildErr == nil || inputsMoved {
			var err error
			if payload, err = json.Marshal(out); err != nil {
				buildErr, inputsMoved = err, false
			}
		}
		// A Home without a row that failed is better than a newer one that lacks it.
		if cacheable && (buildErr == nil || inputsMoved) && (!dropped || moved == nil || moved.dropped || moved.scope != scope) {
			moved = &movedBootstrap{scope: scope, access: access, dropped: dropped, out: out, plain: lease.plain, heroes: lease.heroes, entry: &bootstrapEntry{revision: before, freshness: freshness,
				expires: lease.expires, until: until, checks: checks, payload: payload, rows: lease.rows}}
		}
		if pending != nil {
			if lease.partial || revisionMoved {
				slog.DebugContext(finalCtx, "Vela bootstrap assembly changed or incomplete",
					"partial", lease.partial, "pending_work", pendingWork.Load(), "revision_moved", revisionMoved, "publication_moved", publicationMoved, "pending_publication", pendingPublication)
			}
			i.bootstrapMu.Lock()
			total := len(payload)
			for key, old := range i.bootstraps {
				if key != scope {
					total += old.bytes()
				}
			}
			canKeep := temporalCacheable && !dropped && total <= bootstrapBytes
			// HEAD can retry to prime the wire cache. On GET only a change in
			// this viewer's publication warrants a second full assembly.
			retryPublication := publicationMoved
			if pendingPublication && r.Method == http.MethodHead {
				retryPublication = cmp.Or(retryPublication, "pending-home-work")
			}
			if buildErr == nil && canKeep && retryPublication != "" && attempt+1 < bootstrapAttempts {
				buildErr, reason = frontend.ErrRowViewStale, retryPublication
			}
			if buildErr == nil && canKeep && !revisionMoved && !pendingPublication && publicationMoved == "" {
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
			if attempt+1 == bootstrapAttempts && fallback != nil && i.bootstrapEntryLive(fallback) && fallback.checks.Valid(finalCtx) &&
				i.validateBootstrapRows(finalCtx, fallback.rows, fallback.expires) == nil {
				if current, freshness, ok := i.bootstrapRightsHold(request, access, fallback); ok && sameBootstrapTitles(fallback, current, freshness) {
					varyLanguage(w)
					cacheWithRevision(w, r, fallback.payload, fallback.revision.Viewer)
					return
				}
			}
			slog.DebugContext(finalCtx, "Vela bootstrap is built again", "why", cmp.Or(reason, "assembly"), "attempt", attempt+1)
			stale = append(stale, cmp.Or(reason, "assembly"))
			refresh = refresh || refreshRows
			continue
		}
		if buildErr != nil {
			fail(w, buildErr, r)
			return
		}
		varyLanguage(w)
		// A visit with a dropped row is never retained above, but it still carries its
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
	// The viewer waits for a Home, and the one just built is whole. It goes out
	// once, unstored, if they may still see all of it; the next opening builds
	// the current one.
	if moved != nil && moved.scope == scope {
		body := i.movedBootstrapBody(request, moved)
		if body == nil {
			slog.WarnContext(request.Context(), "Vela Home changed while it was being built", "attempts", bootstrapAttempts, "changed", strings.Join(stale, ","))
			fail(w, &bootstrapChangedError{}, request)
			return
		}
		slog.InfoContext(request.Context(), "Vela Home moved on while it was being built and is sent as built", "attempts", bootstrapAttempts, "changed", strings.Join(stale, ","))
		varyLanguage(w)
		cacheWithRevision(w, request, body, moved.entry.revision.Viewer)
		return
	}
	slog.WarnContext(r.Context(), "Vela Home changed while it was being built", "attempts", bootstrapAttempts, "changed", strings.Join(stale, ","))
	fail(w, &bootstrapChangedError{}, r)
}

// bootstrapAccess is what decides, beside the revisions of a Home, who may see it.
type bootstrapAccess struct {
	viewer                              *frontend.Viewer
	token                               string
	spoilerFree, plexHomeSwitch, liveTV bool
	screens                             uint64
}

type movedBootstrap struct {
	scope   string
	access  bootstrapAccess
	dropped bool // a row failed and is missing
	out     object
	plain   map[string]bool
	heroes  map[string]heroSource
	entry   *bootstrapEntry
}

// bootstrapRightsHold reads again everything that says what a viewer may see,
// except which titles there are.
func (i *instance) bootstrapRightsHold(request *http.Request, access bootstrapAccess, entry *bootstrapEntry) (frontend.HomeRevision, frontend.PageFreshness, bool) {
	source, ok := i.host.Experience.(homeRevisionSource)
	if !ok {
		return frontend.HomeRevision{}, frontend.PageFreshness{}, false
	}
	ctx := bootstrapReadContext(request.Context())
	v, token, err := i.viewer(request.WithContext(ctx))
	if err != nil || token != access.token || !reflect.DeepEqual(v, access.viewer) {
		return frontend.HomeRevision{}, frontend.PageFreshness{}, false
	}
	current, available, err := source.HomeRevision(ctx, v)
	// The viewer's own rules are part of Listing as well, but they are limits.
	if err != nil || !available || current.ViewerVisibility != entry.revision.ViewerVisibility {
		return frontend.HomeRevision{}, frontend.PageFreshness{}, false
	}
	spoilerFree, err := i.viewerSpoilerFree(ctx, v)
	freshness := i.bootstrapFreshness()
	return current, freshness, err == nil && spoilerFree == access.spoilerFree && i.plexHomeSwitchAllowed(v) == access.plexHomeSwitch &&
		i.liveTVAvailable(ctx, v) == access.liveTV && access.screens == i.screensGeneration() && sameBootstrapRights(entry.freshness, freshness)
}

// sameBootstrapTitles reports that no title changed since the entry was built.
// Policy and the full access inputs count every change to one.
func sameBootstrapTitles(entry *bootstrapEntry, current frontend.HomeRevision, freshness frontend.PageFreshness) bool {
	return current.Policy == entry.revision.Policy && sameBootstrapAccess(entry.freshness, freshness)
}

// movedBootstrapBody returns what may go out of a Home that was whole when
// something moved, or nil. Its rows can be out of date when only what it lists
// moved. Once any title changed, every row has to pass the full check with the
// limits of now, and rows whose name can tell of a title stay away.
func (i *instance) movedBootstrapBody(request *http.Request, moved *movedBootstrap) json.RawMessage {
	entry := moved.entry
	ctx := bootstrapReadContext(request.Context())
	rowsErr := i.validateBootstrapRows(ctx, entry.rows, entry.expires)
	if rowsErr != nil && !retryBootstrap(rowsErr) || !i.bootstrapEntryLive(entry) {
		return nil
	}
	evidence := entry.checks.Valid(ctx)
	// Last, so that a right taken away during the checks above still counts.
	current, freshness, ok := i.bootstrapRightsHold(request, moved.access, entry)
	if !ok {
		return nil
	}
	if sameBootstrapTitles(entry, current, freshness) {
		if evidence && (rowsErr == nil || current != entry.revision || freshness != entry.freshness) {
			return entry.payload
		}
		return nil
	}
	if _, checked := i.host.Experience.(frontend.RowViewValidator); !checked || rowsErr != nil {
		return nil
	}
	return moved.withoutTellingRows()
}

// withoutTellingRows returns the Home with only the rows that were checked and
// whose own name tells of no title, or nil when none is left.
func (m *movedBootstrap) withoutTellingRows() json.RawMessage {
	rows, _ := m.out["rows"].([]object)
	kept := make([]object, 0, len(rows))
	for _, row := range rows {
		if id, _ := row["id"].(string); m.plain[id] {
			kept = append(kept, row)
		}
	}
	if len(kept) == 0 {
		return nil
	}
	out := maps.Clone(m.out)
	out["rows"] = kept
	if _, banner := out["heroes"]; banner {
		// A hero says why it is there, so it is picked from these rows again.
		delete(out, "heroes")
		if heroes := heroesFromRows(kept, m.heroes); len(heroes) > 0 {
			out["heroes"] = heroes
		}
	}
	body, err := json.Marshal(out)
	if err != nil {
		return nil
	}
	return body
}

func (i *instance) awaitLiveRows(ctx context.Context, v *frontend.Viewer) {
	source, ok := i.host.LiveTV.(interface {
		AwaitHomeRows(context.Context, *frontend.User)
	})
	if !ok || v == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, liveRowsWait)
	defer cancel()
	frontend.DuringLateRows(ctx, func() {
		_ = frontend.DuringPublicationWait(ctx, func() error {
			source.AwaitHomeRows(ctx, v)
			return nil
		})
	})
}

// bootstrapInputsChanged names the inputs that moved between the start and
// the end of an assembly, or returns "" when none did.
func bootstrapInputsChanged(available bool, before, after frontend.PageFreshness, screens, spoilerFree, plexHomeSwitch, liveTV bool) string {
	var changed []string
	if !available {
		changed = append(changed, "home-revision")
	}
	for _, field := range []struct {
		name          string
		before, after uint64
	}{
		{"availability", before.Availability, after.Availability},
		{"config", before.Config, after.Config},
		{"layout", before.Layout, after.Layout},
		{"grants", before.Grants, after.Grants},
		{"accounts", before.Accounts, after.Accounts},
		{"safety", before.Safety, after.Safety},
		{"libraries", before.Libraries, after.Libraries},
		{"images", before.Images, after.Images},
		{"screens-freshness", before.Screens, after.Screens},
	} {
		if field.before != field.after {
			changed = append(changed, field.name)
		}
	}
	if screens {
		changed = append(changed, "screens")
	}
	if spoilerFree {
		changed = append(changed, "spoiler-free")
	}
	if plexHomeSwitch {
		changed = append(changed, "plex-home-switch")
	}
	if liveTV {
		// The availability worker can resolve a cold viewer's optimistic
		// Live TV capability without changing any Home row revisions.
		changed = append(changed, "live-tv")
	}
	return strings.Join(changed, "+")
}

// homeRevisionChange names the part of the viewer's Home revision that moved.
func homeRevisionChange(before, after frontend.HomeRevision) string {
	switch {
	case before.Policy != after.Policy:
		return "home-policy"
	case before.Listing != after.Listing:
		return "home-listing"
	default:
		return "home-revision"
	}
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

// sameBootstrapRights is sameBootstrapAccess without what a library sync moves:
// titles, their pictures and whether they can be played.
func sameBootstrapRights(a, b frontend.PageFreshness) bool {
	for _, f := range []*frontend.PageFreshness{&a, &b} {
		f.Availability, f.Libraries, f.Accounts, f.Images = 0, 0, 0, 0
	}
	return sameBootstrapAccess(a, b)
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
	return frontend.PageFreshness{Availability: f.Availability, Config: f.Config, Layout: f.Layout, Grants: f.Grants, Accounts: f.Accounts, Safety: f.Safety, Libraries: f.Libraries, Images: f.Images, Screens: f.Screens,
		LibraryRights: f.LibraryRights, AccountAccess: f.AccountAccess}
}
