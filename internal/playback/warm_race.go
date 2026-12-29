package playback

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type warmOpenOwnerKey struct{}
type warmOpenWinnerKey struct{}
type warmPlayRaceKey struct{}
type localSourceRecheckKey struct{}

const (
	warmRacePending uint32 = iota
	warmRaceWarm
	warmRacePlay
)

type warmPlayRace struct {
	id         identity
	entry      *warmEntry
	resolution *core.Resolution
	weigh      bool // Play weighs resolution like any other: it may not be the best
	viewer     core.User
	published  bool
	winner     atomic.Uint32
}

func warmRaceFrom(ctx context.Context) *warmPlayRace {
	race, _ := ctx.Value(warmPlayRaceKey{}).(*warmPlayRace)
	return race
}

func isWarmPlay(ctx context.Context) bool {
	return core.ExplicitPlay(ctx) || core.IsPlaybackDelivery(ctx)
}

// selectInitial joins a compatible Jellyfin detail warm during discovery.
// Once a candidate is known, Play can open it while the warm open is pending.
// Other warm races continue to give Play its own selection immediately.
func (m *Manager) selectInitial(ctx context.Context, s *session, profile core.QualityProfile, admit func(*generation) error) (selected *generation, err error) {
	if boundedStartup(ctx, s.caps) && !core.IsBackgroundCheck(ctx) && !core.IsUnattendedSearch(ctx) &&
		!core.PrerollPreparation(ctx) && core.IndexerPurpose(ctx) != core.IndexerPurposeDetail && !core.IsSpeculative(ctx) {
		ctx = withPlayHealthBudget(ctx)
	}
	defer func() {
		if err == nil || errors.Is(err, core.ErrNoCopyFound) {
			return
		}
		m.noteUnansweredStart(ctx, s, err)
		s.mu.Lock()
		binding := s.binding
		s.mu.Unlock()
		if binding == core.SourceBindingExplicit || !(isAutoVersionSelector(s.prefer) || s.ident.automaticVersion || binding == core.SourceBindingAuto || binding == core.SourceBindingRemembered) {
			return
		}
		cause := err
		var picked *core.PickedVersionError
		if s.offer.ExactChoice && errors.As(err, &picked) && picked.Cause != nil {
			cause = picked.Cause
		}
		if errors.Is(cause, core.ErrNoCopyFound) {
			err = cause
		} else if errors.Is(cause, core.ErrWrongContent) && !errors.Is(cause, core.ErrTrackNotInRelease) {
			err = core.ErrNoCopyFound
		}
	}()
	if s.trials != nil {
		ctx = s.trials.Context(ctx)
		defer func() {
			if selected != nil {
				s.trials.RejectAlternates(selected.res.NZB, selected.src)
			}
		}()
	}
	if !isWarmPlay(ctx) || core.CachedIndexerSearch(ctx) || core.IndexerPurpose(ctx) == core.IndexerPurposeDetail ||
		core.IsUnattendedSearch(ctx) || core.PrerollPreparation(ctx) ||
		s.caps.BroadcastReadyRelease != "" || s.offer.SameTier || !isAutoVersionSelector(s.prefer) {
		return m.selectInitialSource(ctx, s, profile, admit)
	}
	// Pending warms can win before ordinary source ranking. Let the
	// resolver admit local files first when the viewer can reach one.
	if !s.exact && m.mayHaveLocalFile(ctx, core.ResolveRequest{Title: s.title, Client: s.caps, User: &s.user}) {
		ctx = context.WithValue(ctx, localSourceRecheckKey{}, true)
		return m.selectInitialSource(ctx, s, profile, admit)
	}
	race := m.claimPendingWarm(ctx, s, profile)
	if race == nil {
		return m.selectInitialSource(ctx, s, profile, admit)
	}
	if race.published && race.resolution == nil {
		// The preparation has ended with a source that isn't the best one known.
		// Play weighs it like any other.
		return m.selectInitialSource(ctx, s, profile, admit)
	}
	if race.published {
		// The joined preparation completed while Play was waiting. Keep its
		// probe and open it under Play's admission rules.
		ctx = context.WithValue(ctx, warmOpenWinnerKey{}, (*sharedSource)(nil))
		return m.selectInitialSource(ctx, s, profile, admit)
	}

	id, entry := race.id, race.entry
	cold, cancelCold := context.WithCancel(context.WithValue(ctx, warmPlayRaceKey{}, race))
	defer cancelCold()
	defer func() {
		m.finishWarmRace(id, entry, selected != nil && race.winner.Load() == warmRacePlay)
	}()
	original := m.titleOriginalLanguage(s.title)
	warmReady := func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.warm[id] == entry && !entry.detailOnly && (entry.openingProven() || entry.probe != nil) &&
			warmAcceptable(entry, profile, s.caps, original)
	}
	searching := time.Now()
	go func() {
		select {
		case <-cold.Done():
			return
		case <-entry.done:
		}
		if !warmReady() {
			return
		}
		if !m.warmLeads(cold, s, entry, false) {
			// The indexers may still name a better one, for a moment.
			select {
			case <-cold.Done():
				return
			case <-time.After(time.Until(searching.Add(core.PreparedPatience))):
			}
			if !warmReady() || !m.warmLeads(cold, s, entry, true) {
				return
			}
		}
		if race.winner.CompareAndSwap(warmRacePending, warmRaceWarm) {
			cancelCold()
		}
	}()

	g, err := m.selectInitialSource(cold, s, profile, admit)
	race.winner.CompareAndSwap(warmRacePending, warmRacePlay)
	if g == nil && ctx.Err() == nil && (race.winner.Load() == warmRaceWarm || warmReady()) {
		race.winner.Store(warmRaceWarm)
		m.mu.Lock()
		source := entry.activeSource
		m.mu.Unlock()
		ctx = context.WithValue(ctx, warmOpenWinnerKey{}, source)
		return m.selectInitialSource(ctx, s, profile, admit)
	}
	return g, err
}

type preparedLeader interface {
	PreparedLeads(ctx context.Context, req core.ResolveRequest, prepared *core.Resolution, waited bool) bool
}

// preparedLeads reports whether Play would choose res itself as things are known
// now, so that it may start without being weighed again. waited: the indexers had
// their time to name a better one.
func (m *Manager) preparedLeads(ctx context.Context, s *session, e *warmEntry, res *core.Resolution, waited bool) bool {
	if res == nil {
		return false
	}
	if !e.nextEpisode {
		return true
	}
	leader, ok := m.deps.Resolver.(preparedLeader)
	if !ok || s.isKind() || m.ownerChoiceCovers(s, res.Release.ID) {
		return true
	}
	u := m.effectiveResolveUser(ctx, s.user)
	req, _, _ := m.sourceSelectionExclusions(ctx, core.ResolveRequest{
		Title: s.title, Client: s.caps, User: &u, Prefer: s.prefer,
	}, s.ident.key, "")
	return leader.PreparedLeads(core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback), req, res, waited)
}

func (m *Manager) warmLeads(ctx context.Context, s *session, e *warmEntry, waited bool) bool {
	m.mu.Lock()
	res := e.res
	m.mu.Unlock()
	return m.preparedLeads(ctx, s, e, res, waited)
}

func (m *Manager) claimPendingWarm(ctx context.Context, s *session, profile core.QualityProfile) *warmPlayRace {
	id := identity{userID: s.ident.userID, clientID: s.ident.clientID, key: s.ident.key, surface: s.ident.surface}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	entry := m.warm[id]
	if entry == nil || !now.Before(entry.expires) {
		id, entry = m.compatibleWarmLocked(id, profile, s.caps, now, true)
	}
	// A matching play-time probe already owns foreground selection.
	// selectInitialSource waits for it through takeWarmResolution.
	if entry == nil || entry.plexTap || (entry.playProbe && !entry.nextEpisode) || !warmSelectionMatches(entry, profile, s.caps) {
		return nil
	}
	joined := false
waitForCandidate:
	for entry.openingUpdate != nil && (entry.opening == nil || entry.probing) && m.warm[id] == entry && ctx.Err() == nil {
		select {
		case <-entry.done:
			break waitForCandidate
		default:
		}
		// Join discovery or a probe already in progress. A pending open
		// with a known candidate can still be taken over by Play.
		changed := entry.openingUpdate
		m.mu.Unlock()
		select {
		case <-changed:
		case <-entry.done:
		case <-ctx.Done():
		}
		m.mu.Lock()
		joined = true
	}
	if m.warm[id] != entry || ctx.Err() != nil {
		return nil
	}
	select {
	case <-entry.done:
		if joined && !entry.detailOnly && entry.probe != nil {
			res := entry.res
			m.mu.Unlock()
			leads := m.preparedLeads(ctx, s, entry, res, false)
			m.mu.Lock()
			if !leads {
				res = nil
			}
			return &warmPlayRace{published: true, resolution: res}
		}
		return nil
	default:
	}
	if !entry.claimOpening() {
		return nil
	}
	if entry.openingUpdate != nil {
		entry.playOpenRacers++
	}
	var resolution *core.Resolution
	weigh := false
	if entry.opening != nil && (s.exact || entry.openingPinned || !m.preparedSourceCoolingDownLocked(ctx, s.ident.key, s.prefer, entry.opening, m.now())) {
		snapshot := *entry.opening
		if snapshot.ProfileIdentity == "" {
			snapshot.ProfileIdentity = entry.profileKey
		}
		resolution = &snapshot
		m.mu.Unlock()
		weigh = !m.preparedLeads(ctx, s, entry, resolution, false)
		m.mu.Lock()
	}
	return &warmPlayRace{id: id, entry: entry, resolution: resolution, weigh: weigh, viewer: entry.resolveViewer}
}

func (e *warmEntry) notifyCandidateChangedLocked() {
	if e.openingUpdate != nil {
		close(e.openingUpdate)
		e.openingUpdate = make(chan struct{})
	}
}

// claimWarmProbe arbitrates the probe after a speculative open. A Play
// taking over the open owns the probe until it admits a source or gives up.
func (m *Manager) claimWarmProbe(ctx context.Context, id identity, entry *warmEntry) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for m.warm[id] == entry && ctx.Err() == nil {
		if entry.playOpenRacers == 0 {
			entry.probing = true
			entry.notifyCandidateChangedLocked()
			return true
		}
		changed := entry.openingUpdate
		m.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
		}
		m.mu.Lock()
	}
	return false
}

func (m *Manager) finishWarmRace(id identity, entry *warmEntry, playWon bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if entry.openingUpdate != nil {
		entry.playOpenRacers--
		entry.notifyCandidateChangedLocked()
	}
	entry.releaseOpeningClaim()
	if !playWon || m.warm[id] != entry {
		return
	}
	entry.cancelMu.Lock()
	inUse := entry.openingClaims > 0 || entry.openingTaken
	cancel := entry.cancel
	entry.cancelMu.Unlock()
	if inUse {
		return
	}
	select {
	case <-entry.done:
		// Preserve published facts for metadata and a later Play. End the
		// losing warm's optional work and let its worker release the source.
		entry.revokeExtras()
		if cancel != nil {
			cancel()
		}
	default:
		m.removeWarmLocked(id)
		entry.cancelOpening()
	}
}
