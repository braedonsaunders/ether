package resolver

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/vault"
)

// rescueCandidates is the single discovery/ranking path for both empty-search
// and failed-health rescues. It never reconsiders already observed releases.
func (s *Service) rescueCandidates(ctx context.Context, req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, seen []core.Release, trace *Trace, pinID, trigger string) ([]candidate, []core.Release, bool, error) {
	started := time.Now()
	rescueCtx := ctx
	if pool, _ := ctx.Value(unverifiedPoolKey{}).(*unverifiedPool); pool != nil && !pool.playDeadline.IsZero() {
		var cancel context.CancelFunc
		rescueCtx, cancel = context.WithDeadline(ctx, pool.playDeadline)
		defer cancel()
	}
	rescued, path := s.searchRescue(rescueCtx, search)
	trace.RescueTrigger = trigger
	trace.RescueDuration = time.Since(started)
	if path != "" {
		trace.Discovery = append(trace.Discovery, DiscoveryTrace{Path: path, Count: len(rescued), Rescue: true})
	}
	extra := novelReleases(seen, rescued)
	if len(extra) == 0 {
		return nil, seen, false, nil
	}
	s.rememberReleases(req.Title, extra)
	candidates, rejected, err := s.rankCandidates(ctx, req, search, profile, extra, trace, pinID)
	return candidates, append(seen, extra...), rejected, err
}

func (s *Service) acceptResolution(ctx context.Context, key core.RatingKey, candidates []candidate, index int, nzb []byte, trace *Trace) *core.Resolution {
	if candidates[index].rel.IndexerID != vault.IndexerID {
		s.setAvailability(ctx, int64(key), true, s.searchTTL())
	}
	trace.Winner = candidates[index].rel.ID
	return s.resolution(key, candidates, index, nzb, trace)
}

type preferredOutcome struct {
	candidates []candidate
	resolution *core.Resolution
	attempted  bool
	optimistic bool
	transient  error
}

// resolvePreferred handles the explicit viewer choice or owner's pin before
// ordinary source preparation. Transient errors survive only as a fallback if
// the remaining candidates also fail.
func (s *Service) resolvePreferred(ctx context.Context, req core.ResolveRequest, pin *Pin, candidates []candidate, trace *Trace, race int) (preferredOutcome, error) {
	out := preferredOutcome{candidates: candidates}
	pinID := ""
	if pin != nil {
		pinID = pin.Release.ID
	}
	prefer := req.Prefer
	if prefer == "" {
		prefer = pinID
	}
	if prefer == "" {
		return out, nil
	}
	index := -1
	for i := range candidates {
		if candidates[i].rel.ID == prefer {
			index = i
			break
		}
	}
	note := func(status PinStatus, reason, display string) {
		if pin != nil {
			s.notePinForClient(ctx, req.Title.Key, pinID, status, reason, clientDisplayName(req.Client))
			trace.PinStatus = display
		}
	}
	if index < 0 {
		reason := candidateReason(trace, pinID)
		note(PinRejected, reason, "rejected: "+reason)
		if req.PreferredOnly {
			return out, core.ErrNotAvailable
		}
		s.log.Info("preferred release not among candidates; using normal ranking", "title", req.Title.Key, "preferred_ref", logredact.Fingerprint(prefer))
		return out, nil
	}
	out.attempted = true
	cand := candidates[index]
	if s.resolverCfg().OptimisticStart && !channelAvailabilityCheck(ctx) && pin == nil &&
		playbackSearch(ctx) && !core.IsSpeculative(ctx) && !core.IsBackgroundCheck(ctx) &&
		core.PlaybackAudioSearch(ctx) == nil && vault.KeyOf(cand.rel) == "" &&
		!cand.rel.OpensOnDemand() && !cand.rel.GrantedLocalFile() &&
		protocolOf(cand.rel) == core.ProtocolUsenet &&
		!s.isBadRelease(cand.rel) && !s.recentlyFailedRelease(cand.rel) {
		if !reserveSpeculativeCheck(ctx) {
			return out, errHealthBudget
		}
		at := time.Now()
		fetchCtx, cancel := context.WithTimeout(ctx, candidateBudget)
		nzb, fetchErr := s.fetchPlaybackCandidate(fetchCtx, cand.rel)
		cancel()
		trace.Candidates[cand.trace].Attempted = true
		trace.Candidates[cand.trace].FetchDuration = time.Since(at)
		if fetchErr == nil {
			winner := cand
			winner.rel, _ = s.learnReleaseContent(ctx, req.Title.Key, winner.rel, nzb)
			candidates[index] = winner
			trace.Winner = winner.rel.ID
			trace.Candidates[winner.trace].Reason = "optimistic start: health check pending"
			s.optimisticCheck(winner.rel, nzb)
			out.optimistic = true
			res := s.resolution(req.Title.Key, candidates, index, nzb, trace)
			if req.PreferredOnly {
				res.Alternates = nil
			}
			out.resolution = res
			return out, nil
		}
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		trace.Candidates[cand.trace].Rejected = true
		trace.Candidates[cand.trace].Reason = "nzb fetch: " + fetchErr.Error()
		trace.Candidates[cand.trace].err = fetchErr
		if permanentGrabFailure(fetchErr) {
			s.recordFailedValidation(ctx, cand.rel, validation{err: fetchErr})
		}
		if req.PreferredOnly {
			return out, core.ErrNotAvailable
		}
		if !permanentFailure(fetchErr) {
			out.transient = fetchErr
		}
		s.log.Info("preferred release unavailable; falling back to normal ranking", "title", req.Title.Key, "preferred_ref", logredact.Fingerprint(prefer), "outcome", logredact.ErrorKind(fetchErr))
		out.candidates = append(candidates[:index], candidates[index+1:]...)
		if len(out.candidates) == 0 {
			trace.Err = "preferred release unhealthy and no other candidates"
			return out, fmt.Errorf("%q: %w", req.Title.Title, core.ErrNotAvailable)
		}
		return out, nil
	}
	var inconclusive *unverifiedPool
	strictPin := pin != nil && !pin.Fallback
	if pin != nil {
		ctx = core.WithOwnerPinnedRelease(ctx, pinID)
		ctx, _ = core.WithAudioSearch(ctx, nil)
	}
	if strictPin {
		// The owner has already selected this source. Keep an NZB whose
		// sampling merely timed out, without relaxing confirmed failures or
		// the health behaviour of explicit viewer choices and automatic picks.
		// A preferred pin does not need this: normal ranking can play instead.
		ctx, inconclusive = withUnverifiedPool(ctx)
	}
	winner, nzb, err := s.validateCandidates(ctx, []candidate{candidates[index]}, trace, race)
	if strictPin && winner < 0 {
		if res := s.lastResort(ctx, inconclusive, req.Title.Key, []candidate{candidates[index]}, trace); res != nil {
			note(PinHealthy, unverifiedReason, "used unverified")
			out.resolution = res
			return out, nil
		}
	}
	// A confirmed cache miss can be permanent for validation, so its cause
	// lives in the trace even when validateCandidates returns no error.
	if winner < 0 && req.PreferredOnly && pin == nil && playbackSearch(ctx) && !core.AutomaticVersion(ctx) &&
		errors.Is(trace.Candidates[candidates[index].trace].err, core.ErrNotCached) {
		if queued, payload, queueErr, handled := s.uncachedOutcome(ctx, candidates[index:index+1], nil, trace); handled {
			if queued >= 0 {
				out.resolution = s.acceptResolution(ctx, req.Title.Key, candidates, index, payload, trace)
			}
			return out, queueErr
		}
	}
	switch {
	case err != nil:
		note(PinUnavailable, err.Error(), "unavailable: "+err.Error())
		if ctx.Err() != nil || len(candidates) == 1 {
			trace.Err = err.Error()
			return out, err
		}
		out.transient = err
	case winner >= 0:
		note(PinHealthy, "", "used")
		out.resolution = s.acceptResolution(ctx, req.Title.Key, candidates, index, nzb, trace)
		if pin != nil && pin.Fallback {
			out.resolution.PreferenceUsed = pinID
		}
		return out, nil
	default:
		reason := candidateReason(trace, pinID)
		note(PinUnhealthy, reason, "unhealthy: "+reason)
	}
	if req.PreferredOnly {
		return out, core.ErrNotAvailable
	}
	s.log.Info("preferred release unavailable; falling back to normal ranking", "title", req.Title.Key, "preferred_ref", logredact.Fingerprint(prefer), "outcome", logredact.ErrorKind(err))
	out.candidates = append(candidates[:index], candidates[index+1:]...)
	if len(out.candidates) == 0 {
		trace.Err = "preferred release unhealthy and no other candidates"
		return out, fmt.Errorf("%q: %w", req.Title.Title, core.ErrNotAvailable)
	}
	return out, nil
}
