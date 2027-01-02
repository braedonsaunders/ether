package playback

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

// sessionFitsSelection also checks whether a tighter delivery request merits
// a fresh source selection.
func (m *Manager) sessionFitsSelection(ctx context.Context, s *session, caps core.ClientCaps, prefer string, exact bool) bool {
	if s == nil || s.closed || s.exact != exact {
		return false
	}
	// A later request that allows conversion needs its own source selection
	// and must not inherit the previous session's copy-only recovery rules.
	if (s.caps.NoVideoTranscode || s.noVideoTranscodeActive()) && !m.videoOff(caps) {
		return false
	}
	if caps.Protocol == "vela" && !exact && isAutoVersionSelector(prefer) {
		if caps.HDR10 != s.caps.HDR10 || caps.DolbyVision != s.caps.DolbyVision ||
			caps.DVProfilesExplicit != s.caps.DVProfilesExplicit || caps.DolbyVisionBaseOnly != s.caps.DolbyVisionBaseOnly ||
			!slices.Equal(caps.HDRFormats, s.caps.HDRFormats) ||
			!slices.Equal(caps.DVProfiles, s.caps.DVProfiles) ||
			!slices.Equal(caps.DVProfileVariants, s.caps.DVProfileVariants) {
			return false
		}
		if caps.HDR10 || caps.DolbyVision {
			s.mu.Lock()
			stopped := s.viewerState == "stopped" || s.stoppedBySurface
			s.mu.Unlock()
			if stopped {
				return false
			}
		}
	}
	g := s.current()
	if g == nil || m.releaseBlockedLocally(g.releaseID()) {
		return false
	}
	// A seek or track change can ask for a new decision on the open
	// link. Only a new play needs an account to open another link.
	if !s.isKind() && g.res != nil && !m.playbackAccountAvailable(g.res.Release) {
		s.mu.Lock()
		continuing := !s.preparedOnly && !s.stoppedBySurface && s.viewerState != "stopped" && s.stopAt.IsZero()
		s.mu.Unlock()
		if !continuing {
			return false
		}
	}
	if !exact && isAutoVersionSelector(prefer) {
		req := core.ResolveRequest{Title: s.title, Client: caps, User: &s.user, Prefer: prefer}
		if (!s.isKind() && g.res != nil && !m.sourceAllowedByAlwaysUsenet(g.res.Release)) ||
			!m.ownerPinAllowsRequest(req, g.releaseID()) || !m.preferenceAllows(s, g.releaseID(), nil) {
			return false
		}
	}
	if caps.Protocol == "vela" && !exact && isAutoVersionSelector(prefer) {
		if selection, _ := core.PlaybackSourceDecision(ctx); selection.Options.SDRViewportMaxWidth >= 2 &&
			selection.Options.SDRViewportMaxHeight >= 2 && !m.ownerChoiceCovers(s, g.releaseID()) &&
			!m.rememberedChoiceAllows(ctx, s, g.releaseID()) {
			return false
		}
	}

	if caps.QualityRuleMaxHeight > 0 && g.res != nil {
		g.mu.Lock()
		exceeds := exceedsRuleHeight(caps.QualityRuleMaxHeight, g.res.Release, g.info)
		g.mu.Unlock()
		if exceeds {
			return false
		}
	}
	if !exact && isAutoVersionSelector(prefer) && exceedsNewSourceSize(ctx, s, g) {
		return false
	}
	if m.sessionNeedsVideoTranscode(ctx, s, g, caps) {
		return false
	}
	if (exact || !isAutoVersionSelector(prefer)) && g.releaseID() != prefer {
		// Reuse a session opened for the same configured slot, including a
		// lower tier when that slot's preferred height was unavailable.
		if !g.res.AcceptsVersion(prefer) && (exact || !core.IsExplicitVersionSlotSelector(prefer) || s.prefer != prefer) {
			return false
		}
	}
	if !exact && isAutoVersionSelector(prefer) && !caps.DefaultRemoteBitrate && caps.MaxBitrateKbps > 0 &&
		(s.caps.DefaultRemoteBitrate || caps.ExplicitMaxBitrate && !s.caps.ExplicitMaxBitrate ||
			s.caps.MaxBitrateKbps <= 0 || caps.MaxBitrateKbps < s.caps.MaxBitrateKbps) &&
		g.res != nil && !fitsRequestedBitrate(g.res.Release, g.infoSnapshot(), s.title, caps.MaxBitrateKbps) {
		return false
	}
	if caps.Download && g.res != nil {
		info := g.infoSnapshot()
		if exceedsRuleHeight(caps.MaxHeight, g.res.Release, info) || !rememberedInfoCodecCurrent(info, caps) {
			return false
		}
		dur := info.Duration
		if dur <= 0 && s.title != nil {
			dur = s.title.Runtime
		}
		if !sourceFitsBitrate(g.res.Release.Size, dur, info.BitrateKbps, caps.MaxBitrateKbps) {
			return false
		}
	}
	return true
}

// Give Auto a fresh source choice if an existing session exceeds a newly
// tightened dimension. A repeated request can reuse a source already picked
// at that size, including when it needs to be scaled.
func exceedsNewSourceSize(ctx context.Context, s *session, g *generation) bool {
	selection, ok := core.PlaybackSourceDecision(ctx)
	if !ok || !selection.Options.AllowStreamSizeLimit || g.res == nil {
		return false
	}
	width, height := selection.Options.MaxWidth, selection.Options.MaxHeight
	tighterWidth := width > 0 && (s.sourceMaxWidth == 0 || width < s.sourceMaxWidth)
	tighterHeight := height > 0 && (s.sourceMaxHeight == 0 || height < s.sourceMaxHeight)
	if !tighterWidth && !tighterHeight {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if v := g.info.Video(); v != nil {
		displayWidth, _ := core.DisplayVideoSize(v)
		return tighterWidth && max(v.Width, displayWidth) > width || tighterHeight && v.Height > height
	}
	return tighterHeight && g.res.Release.Info.Height > height
}

func prefersFreshQualitySource(s *session, res *core.Resolution, cached *probeCache) bool {
	if res == nil {
		return false
	}
	var info core.MediaInfo
	if cached != nil {
		info = cached.info
	}
	caps := s.caps
	return (!caps.DefaultRemoteBitrate && caps.MaxBitrateKbps > 0 &&
		!fitsRequestedBitrate(res.Release, info, s.title, caps.MaxBitrateKbps)) ||
		(caps.PreferredSourceHeight >= 720 && (res.Release.Info.Height == 0 || res.Release.Info.Height > caps.PreferredSourceHeight))
}

func fitsRequestedBitrate(release core.Release, info core.MediaInfo, title *core.Title, limit int) bool {
	if !info.Estimated && info.BitrateKbps > 0 {
		return info.BitrateKbps <= limit
	}
	duration := info.Duration
	if duration <= 0 && title != nil {
		duration = title.Runtime
	}
	return sourceFitsBitrate(release.Size, duration, info.BitrateKbps, limit)
}

// Use measured dimensions when available and the release tier otherwise.
func exceedsRuleHeight(limit int, release core.Release, info core.MediaInfo) bool {
	if limit <= 0 {
		return false
	}
	if video := info.Video(); !info.Estimated && video != nil && video.Height > 0 {
		return warmResolutionHeight(video.Width, video.Height) > limit
	}
	return release.Info.Height > limit
}

// promotePreparedLocked moves a deferred preparation onto id and returns any
// sessions it supersedes on this client surface. Caller holds m.mu.
func (m *Manager) promotePreparedLocked(id, variantID identity, prep *session, replaceOtherTitles bool) []string {
	if prep == nil || prep.closed || m.sessions[prep.id] != prep {
		return nil
	}
	if variantID != id && m.byIdent[variantID] == prep {
		delete(m.byIdent, variantID)
	}
	var replaced []string
	if old := m.byIdent[id]; old != nil && old != prep {
		replaced = append(replaced, old.id)
	}
	// A session's ident never changes once created: it is read without
	// locks across playback. The promoted session answers for id through
	// byIdent, and detach removes that alias with it.
	m.byIdent[id] = prep
	prep.alias, prep.hasAlias = id, true
	prep.mu.Lock()
	if prep.preparedOnly {
		prep.resetStartupDeliveryLocked()
	}
	prep.preparedOnly = false
	prep.switchFrom = ""
	prep.mu.Unlock()
	if !replaceOtherTitles {
		return replaced
	}
	for _, o := range m.sessions {
		if o != prep && o.ident.userID == id.userID && o.ident.clientID == id.clientID && o.ident.surface == id.surface && o.ident.key != id.key {
			replaced = append(replaced, o.id)
		}
	}
	return replaced
}

func (m *Manager) stopReplaced(ctx context.Context, replaced []string) {
	seen := make(map[string]struct{}, len(replaced))
	for _, old := range replaced {
		if old == "" {
			continue
		}
		if _, dup := seen[old]; dup {
			continue
		}
		seen[old] = struct{}{}
		m.stop(ctx, old)
	}
}

// raisedPickKey carries the copy Auto chooses at a raised quality to the open
// that replaces the session.
type raisedPickKey struct{}

func raisedPick(ctx context.Context) *core.Resolution {
	pick, _ := ctx.Value(raisedPickKey{}).(*core.Resolution)
	return pick
}

// qualityRaised reports that next allows a higher quality than prev: a higher
// bitrate or picture size, or no limit where there was one.
func qualityRaised(prev, next core.ClientCaps) bool {
	if prev.UploadBudgetCapKbps > 0 || next.UploadBudgetCapKbps > 0 {
		// The shared upload budget moves with other streams, not the viewer.
		prev.MaxBitrateKbps, next.MaxBitrateKbps = 0, 0
	}
	if prev.DefaultRemoteBitrate {
		prev.MaxBitrateKbps = 0
	}
	raised := func(from, to int) bool { return from > 0 && (to == 0 || to > from) }
	return raised(prev.MaxBitrateKbps, next.MaxBitrateKbps) || raised(prev.MaxHeight, next.MaxHeight) ||
		raised(prev.PreferredSourceHeight, next.PreferredSourceHeight)
}

// outgrownSession returns the session this Play would continue although the
// viewer has raised the quality and Auto now chooses another copy, and that
// copy. A request may only leave its limit out, so the limits alone replace
// nothing.
func (m *Manager) outgrownSession(ctx context.Context, id identity, caps core.ClientCaps, prefer string) (*session, *core.Resolution) {
	checker, ok := m.deps.Resolver.(preparedAutoRechecker)
	if !ok {
		return nil, nil
	}
	m.mu.Lock()
	s := m.byIdent[id]
	m.mu.Unlock()
	if s == nil || s.exact || s.isKind() || !isAutoVersionSelector(s.prefer) || !isAutoVersionSelector(prefer) {
		return nil, nil
	}
	s.mu.Lock()
	weighed := s.caps
	if s.weighed != nil {
		weighed = *s.weighed
	}
	s.mu.Unlock()
	g := s.current()
	if g == nil || g.res == nil || !qualityRaised(weighed, caps) || m.ownerChoiceCovers(s, g.releaseID()) {
		return nil, nil
	}
	current := *g.res
	req := s.sourceSelectionExclusions(ctx, core.ResolveRequest{Title: s.title, Client: caps, User: &s.user, Prefer: prefer,
		Exclude: slices.Clone(current.FailedReleases)}, "")
	// A half-watched title keeps its copy only until the viewer asks for more.
	req.ResumePlayback = false
	next, err := checker.RecheckPreparedAuto(core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback), req, &current)
	if err != nil || next == nil {
		return nil, nil
	}
	if next.Release.ID == current.Release.ID {
		s.mu.Lock()
		s.weighed = &caps
		s.mu.Unlock()
		return nil, nil
	}
	return s, next
}
