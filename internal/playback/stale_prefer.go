package playback

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/releasehealth"
)

// payloadIdentity extracts exact payload/content identity keys from res
// while omitting Name, so SameReleaseContent skips identical NZB/payload
// mirrors across indexers without blocking an independent healthy repost that
// shares the same scene release name.
func payloadIdentity(res *core.Resolution) core.Release {
	if res == nil {
		return core.Release{}
	}
	rel := core.Release{
		ID:         res.Release.ID,
		ContentID:  res.Release.EffectiveContentID(),
		InfoHash:   res.Release.InfoHash,
		SourceHash: res.Release.SourceHash,
		StreamURL:  res.Release.StreamURL,
		GUID:       res.Release.GUID,
		Indexer:    res.Release.Indexer,
	}
	if len(res.NZB) > 0 {
		if rel.SourceHash == "" {
			rel.SourceHash = fmt.Sprintf("%x", sha256.Sum256(res.NZB))
		}
		if rel.ContentID == "" {
			if cid := nzb.ContentID(res.NZB); cid != "" {
				rel.ContentID = cid
			}
		}
	}
	return rel
}

func excludedResolution(exclusions core.ReleaseExclusions, res *core.Resolution) bool {
	return exclusions.Match(res.Release) != core.ReleaseNotExcluded ||
		exclusions.HasContent() && exclusions.MatchesContent(payloadIdentity(res))
}

// sourceSelectionExclusions keeps earlier attempts out of discovery and alternate opens.
func (s *session) sourceSelectionExclusions(ctx context.Context, req core.ResolveRequest, ownerPreference string) core.ResolveRequest {
	req.Exclude = slices.Clone(req.Exclude)
	for _, id := range core.TriedVersions(ctx) {
		if id != ownerPreference && !slices.Contains(req.Exclude, id) {
			req.Exclude = append(req.Exclude, id)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// A title half watched keeps its copy, also where no resume record names it.
	req.ResumePlayback = req.ResumePlayback || s.resumed
	for id := range s.openFailures {
		if id != ownerPreference && !slices.Contains(req.Exclude, id) {
			req.Exclude = append(req.Exclude, id)
		}
	}
	return req
}

// A cancelable child (such as a race against a warm open) can report Canceled
// when the underlying startup clock expires. Its cause preserves the event.
func playbackAttemptTimedOut(ctx context.Context) bool {
	return errors.Is(ctx.Err(), context.DeadlineExceeded) ||
		errors.Is(context.Cause(ctx), core.ErrPlaybackSourceTimeout) ||
		errors.Is(context.Cause(ctx), context.DeadlineExceeded)
}

func invalidatesWarmPick(err error, fromResume bool) bool {
	if err == nil || permanentSourceFailure(err) || errors.Is(err, core.ErrPlaybackSourceArriving) || errors.Is(err, core.ErrSourceResting) {
		return false
	}
	if errors.Is(err, core.ErrPlaybackSourceTimeout) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	// A saved source can fail quickly on resume. Keep the cached selection
	// unless its open actually timed out.
	if fromResume || !core.SourceRetryAt(err).IsZero() {
		return false
	}
	var mismatch *runtimeMismatchError
	if errors.As(err, &mismatch) || isPlaybackFileFailure(err) || errors.Is(err, errChannelSourceLimit) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, core.ErrLocalRootOffline) ||
		errors.Is(err, releasehealth.ErrBlocked) ||
		errors.Is(err, core.ErrVersionUnavailable) ||
		errors.Is(err, core.ErrReleaseIdentity) ||
		errors.Is(err, core.ErrNotCached) ||
		errors.Is(err, core.ErrStreamLimit) ||
		errors.Is(err, core.ErrPreparing) ||
		errors.Is(err, core.ErrDownloadQueued) ||
		errors.Is(err, core.ErrDownloadLimit) ||
		errors.Is(err, core.ErrDownloadRefused) ||
		transientDatabaseOpen(err) {
		return false
	}
	return true
}

// noteFailedAttempt keeps a copy that failed for a moment, or sent nothing, out of
// what this press of Play chooses next. A cached success no longer counts for it
// either. The next press asks it again.
func (m *Manager) noteFailedAttempt(ctx context.Context, key core.RatingKey, res *core.Resolution, err error) {
	if res == nil || res.Release.ID == "" {
		return
	}
	core.NoteTriedVersion(ctx, res.Release.ID, false)
	if errors.Is(err, core.ErrPlaybackSourceTimeout) && !errors.Is(err, core.ErrPlaybackSourceArriving) {
		core.NoteSilentCopy(ctx)
	}
	m.forgetWarmPick(key, res)
}

func (m *Manager) forgetWarmPick(key core.RatingKey, res *core.Resolution) {
	if res == nil || res.Release.ID == "" || core.IsExplicitVersionSlotSelector(res.Release.ID) {
		return
	}
	content := payloadIdentity(res)
	if forgetter, ok := m.deps.Resolver.(interface {
		ForgetTransientPick(core.RatingKey, core.Release)
	}); ok {
		forgetter.ForgetTransientPick(key, content)
	}
}

func (m *Manager) recordPreferenceFallback(ctx context.Context, s *session, played, reason string) {
	if observer, ok := m.deps.Resolver.(core.PreferenceFallbackObserver); ok {
		observer.RecordPreferenceFallback(ctx, core.ResolveRequest{Title: s.title, Prefer: s.prefer}, played, reason)
	}
}

// NoteReleaseSilent ends a queue open that still has not sent anything.
func (m *Manager) NoteReleaseSilent(user *core.User, key core.RatingKey, caps core.ClientCaps, release core.Release) {
	m.forgetWarmPick(key, &core.Resolution{Release: release})
	if user == nil || caps.ClientID == "" {
		return
	}
	id := identity{userID: user.ID, clientID: caps.ClientID, key: key, surface: m.playbackSurface(string(caps.Protocol)), variant: release.ID, exact: true}
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.warm[id]
	if e == nil || !e.arrival.nothingRead(time.Now()) {
		return
	}
	select {
	case <-e.done:
	default:
		m.removeWarmLocked(id)
		e.cancelOpening()
	}
}

// dropSilentFlights ends the opens of the title that everybody left and that read nothing.
// They would go on for a while in case somebody asks again, and hold the connections the
// good copy needs.
func (m *Manager) dropSilentFlights(key core.RatingKey) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for fk, f := range m.flights {
		if fk.id.key == key && f.waiters == 0 && !f.detached && f.fallbackWaiters == 0 && f.arrival != nil && f.arrival.nothingRead(time.Now()) {
			m.cancelFlightLocked(fk, f)
		}
	}
}

// Only checks made since a copy broke in this play can vouch for another one.
func (s *session) doubtOldChecks(ctx context.Context) (context.Context, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.openFailures) == 0 {
		return ctx, false
	}
	return core.WithHealthSince(ctx, s.brokenAt), true
}

func (s *session) hasBrokenCopy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.openFailures) > 0
}

func (s *session) openFailed(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.openFailures[id]
}

func (m *Manager) releaseRejected(ctx context.Context, s *session, r core.Release) bool {
	return slices.Contains(core.TriedVersions(ctx), r.ID) || s.openFailed(r.ID) || m.titleReleaseRejected(ctx, s.ident.key, r)
}
