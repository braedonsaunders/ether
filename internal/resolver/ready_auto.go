package resolver

import (
	"bytes"
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/vault"
)

// resolveReadyAuto checks sources already known for this title before waiting
// for discovery. Candidates still pass the normal profile and identity gates.
// A probe proves compatibility, but only cached or verified sources get an
// admission attempt here. A failed attempt falls through to live discovery.
func (s *Service) resolveReadyAuto(ctx context.Context, req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, prepared *core.Resolution, library, feed []core.Release, trace *Trace) *core.Resolution {
	return s.readyAuto(ctx, req, search, profile, prepared, library, feed, trace, 0)
}

// PreparedLeads reports whether an Auto Play would start prepared right now, as
// the best of what is known. A source that is still being prepared may only
// overtake Play's own choice then. The caller has checked that it was chosen for
// this viewer's profile. waited: the indexers had their time, so that what they
// have named until now decides.
func (s *Service) PreparedLeads(ctx context.Context, req core.ResolveRequest, prepared *core.Resolution, waited bool) bool {
	if req.Title == nil || prepared == nil || len(prepared.NZB) == 0 {
		return false
	}
	if req.User != nil {
		ctx = core.WithCatalogViewer(ctx, req.User)
	}
	dec := decideProfile(s.qualityCfg(), req.Client, req.User, titleTarget(req.Title, s.membershipFor(ctx, req.Title)))
	req.Client = s.playbackRankingCaps(dec.caps)
	source := *prepared
	source.ProfileIdentity, source.PreparedAhead = "", true
	search, mode := s.cachedSearchRequest(req.Title), readyAsk
	req = s.withClientDeliveryBudget(req)
	// Play takes a file from a library before it looks at anything else.
	ahead, gone := s.localFileAhead(core.WithLocalResponse(ctx), req, search, dec.profile, prepared.Release)
	if gone || ahead.ID != "" && !preparedMatchesRelease(prepared, ahead) {
		return false
	}
	var named []core.Release
	if waited {
		mode |= readyAhead
		if live := s.activeLiveSearch(searchCacheKey(search)); live != nil {
			named, _, _ = live.playSnapshot()
		}
	}
	return s.readyAuto(ctx, req, search, dec.profile, &source, named, nil, &Trace{}, mode) != nil
}

// tallestAllowed reports that no other copy could have a larger picture under this
// profile and on this device, so that nothing is lost by not waiting for one.
func tallestAllowed(c candidate, req core.ResolveRequest, profile core.QualityProfile, chosen int) bool {
	limit := 2160
	for _, h := range []int{profile.MaxHeight, req.Client.MaxHeight, req.Client.DeviceMaxHeight, req.Client.PreferredSourceHeight, chosen} {
		if h > 0 {
			limit = min(limit, h)
		}
	}
	return c.pictureTier() >= core.ResolutionTier(0, limit)
}

// pictureTier is the height of c's picture as measured, or as its name says.
func (c candidate) pictureTier() int {
	height := c.rel.Info.Height
	if v := c.media.Video(); c.videoProbed && v != nil {
		height = max(height, core.ResolutionTier(v.Width, v.Height))
	}
	return core.ResolutionTier(0, height)
}

type largestNamed struct {
	tier  int
	until time.Time
}

// noteNoLarger remembers that the indexers had their time for search and named no
// picture larger than tier, so that a title costs Play that time once.
func (s *Service) noteNoLarger(search core.SearchRequest, tier int) {
	now, key := s.now(), searchCacheKey(search)
	s.mu.Lock()
	defer s.mu.Unlock()
	maps.DeleteFunc(s.largestNamed, func(_ string, n largestNamed) bool { return !now.Before(n.until) })
	if s.largestNamed == nil {
		s.largestNamed = map[string]largestNamed{}
	}
	if len(s.largestNamed) < 5000 {
		s.largestNamed[key] = largestNamed{tier, now.Add(s.searchTTL())}
	}
}

func (s *Service) noLargerNamed(search core.SearchRequest, tier int) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n, ok := s.largestNamed[searchCacheKey(search)]
	return ok && tier >= n.tier && s.now().Before(n.until)
}

type readyMode int

const (
	readyAsk   readyMode = 1 << iota // says whether the prepared source would start, and starts nothing
	readyAhead                       // the indexers had their time: what is known now decides
)

// readyAuto is resolveReadyAuto with a mode, 0 for the ordinary one.
func (s *Service) readyAuto(ctx context.Context, req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, prepared *core.Resolution, library, feed []core.Release, trace *Trace, mode readyMode) *core.Resolution {
	if !playbackSearch(ctx) || trace.Speculative || !core.IsAutoVersionSelector(req.Prefer) || req.PreferredOnly ||
		req.Client.Download || req.Client.BroadcastBitrateKbps > 0 || core.DiscNavigation(ctx) ||
		channelAvailabilityCheck(ctx) {
		return nil
	}
	hasPrepared := prepared != nil && len(prepared.NZB) > 0
	if hasPrepared && prepared.ProfileIdentity != "" && prepared.ProfileIdentity != profile.SelectionIdentity() {
		return nil
	}
	selection, hasSelection := core.PlaybackSourceDecision(ctx)
	streamScoped := hasSelection && (selection.Options.AudioStream >= 0 || selection.Options.SubtitleStream >= 0)
	if hasSelection && ((!selection.Options.DirectPlay && !selection.Options.DirectStream) ||
		(streamScoped && !hasPrepared)) {
		return nil
	}
	preparedOnly := mode&readyAsk != 0
	cached, hasSearch := s.searchEntryFor(search)
	if hasSearch && cached.incomplete {
		// The missing sources had their time already for this prepared copy.
		waited := hasPrepared && prepared.PreparedAhead && s.noLargerNamed(search, core.ResolutionTier(0, prepared.Release.Info.Height))
		if mode&readyAhead == 0 && !waited {
			return nil
		}
		hasSearch = false
	}
	mobile := mobileAuto(req.Client)
	// A prepared release already has a payload. It can start while mobile
	// quality ranking refreshes, provided it still passes admission.
	if mobile && !hasSearch && !hasPrepared {
		return nil
	}
	if !hasSearch && hasPrepared {
		s.mu.RLock()
		last := s.searchCache[searchCacheKey(search)]
		s.mu.RUnlock()
		if !last.forgotten && last.serves(search) {
			cached.results = last.results
		}
	}
	pool := slices.Concat(library, feed, cached.results)
	if prepared != nil {
		pool = withRelease(pool, prepared.Release)
		pool = append(pool, prepared.Alternates...)
	}
	if len(pool) == 0 {
		return nil
	}
	if len(library)+len(feed) != 0 || prepared != nil {
		pool = s.normalizeSearchResults(search, pool)
	}
	seen := make(map[string]bool, len(pool))
	pool = slices.DeleteFunc(pool, func(r core.Release) bool {
		duplicate := seen[r.ID]
		seen[r.ID] = true
		return duplicate
	})
	attempt, cancel := context.WithTimeout(ctx, 600*time.Millisecond)
	defer cancel()
	core.NotePrivate(ctx, pool)
	// A vault name can still need the same independent title confirmation
	// as a live result. Spend only the local admission budget on that lookup.
	if s.releaseTitleIDs != nil && releaseTitleLastResortAllowed(ctx, req) {
		var aliases []core.Release
		rcfg, lang := s.resolverCfg(), s.catalogLanguage()
		for _, r := range pool {
			if vault.KeyOf(r) == "" && (prepared == nil || r.ID != prepared.Release.ID) {
				continue
			}
			if strings.HasPrefix(rejectIdentity(r, req.Title, search, lang), "title mismatch") &&
				s.titleMismatchIdentityOnly(core.KeepWork(ctx), r, req.Title, search, lang) &&
				s.titleMismatchPolicyOK(r, req.Title, profile, rcfg, req, false) {
				if info, ok := s.probedMediaIn(ctx, r); ok && info.Video() != nil {
					aliases = append(aliases, r)
				}
			}
		}
		if len(aliases) > 0 {
			lookup, cancelLookup := context.WithTimeout(attempt, 150*time.Millisecond)
			s.prepareReleaseTitlesLastResort(lookup, req.Title, search, aliases)
			cancelLookup()
		}
	}
	local := *trace
	ranked, _, err := s.rankCandidatesLocal(core.WithLocalResponse(attempt), req, search, profile, pool, &local, "", false)
	if err != nil {
		return nil
	}
	favorRequestedSource(ranked, req.Client)
	prioritizeOwnerTracksAt(ranked, declaredHeight(req.Client))
	preferReadyCopy := !mobile && s.preferReadyVelaVideoCopy(ctx, req, ranked, &local)
	s.preferCachedUsenetPeers(attempt, req, ranked, &local)
	rankAutoVideoCopy(ranked)
	keepAudioFallbacksLast(ranked)
	ranked = s.arrangeOneGamble(attempt, req, ranked, &local)
	var baseline candidate
	if prepared != nil {
		baseline.rel = prepared.Release
		if i := slices.IndexFunc(ranked, func(c candidate) bool { return c.rel.ID == prepared.Release.ID }); i >= 0 {
			baseline = ranked[i]
		}
	}
	videoOff, _ := s.transcodeSettingsFor(req.Client)
	preferStereo := releaseparse.EffectiveThreeDMode(profile.ThreeDMode, req.Client) == core.ThreeDPrefer
	var ready []int
	for i, c := range ranked {
		isPrepared := hasPrepared && preparedMatchesRelease(prepared, c.rel)
		// With a cold search cache under Prefer 3D, a 2D source must wait for
		// live discovery to check whether a 3D release exists.
		if !hasSearch && preferStereo && !c.preferredStereo {
			continue
		}
		// Stream indices belong to the probed prepared source; other local
		// candidates do not share its stream numbering.
		if streamScoped && !isPrepared {
			continue
		}
		// On mobile a cold cache normally requires discovery before trying
		// another file. A known copy can replace an incompatible prepared source.
		replacesEncode := c.autoVideo == autoVideoCopy && baseline.autoVideo == autoVideoEncode
		if mobile && !hasSearch && !isPrepared && !replacesEncode {
			continue
		}
		if attempt.Err() != nil {
			return nil
		}
		// Without a complete search a better copy may still be found. What was
		// prepared ahead may start before that only when none can be better.
		if mode&readyAhead == 0 && isPrepared && prepared.PreparedAhead && !hasSearch && !c.localFirst &&
			!tallestAllowed(c, req, profile, selection.Options.MaxHeight) && !s.noLargerNamed(search, c.pictureTier()) {
			continue
		}
		// A prepared next episode has the guard above, the owner's file plays
		// as it is, and once the indexers had their time what is known decides.
		if mode&readyAhead == 0 && !hasSearch && !c.localFirst && !(isPrepared && prepared.PreparedAhead) &&
			!startsUnsearched(c, req, profile) {
			continue
		}
		// Without a complete search, give discovery a chance to find a
		// copy before fast-starting a prepared encode or an unknown source.
		if !hasSearch && c.autoVideo > autoVideoCopy {
			continue
		}
		if !isPrepared && prepared != nil && (c.rel.Info.Edition != baseline.rel.Info.Edition ||
			c.trackPreference < baseline.trackPreference && !cachedUsenetPrecedes(c, baseline)) {
			continue
		}
		if !isPrepared && !c.verified && c.cacheTier == 0 && !s.candidateKnownCached(c) && vault.KeyOf(c.rel) == "" {
			continue
		}
		// A prepared copy without measured media is still being opened. Play opens and
		// measures it itself.
		opening := preparedOnly && isPrepared && !c.videoProbed
		if !s.readyAdmits(ctx, req, profile, c, readyAdmission{selection: selection, videoOff: videoOff,
			skipUncached: isPrepared, opening: opening, estimate: preferReadyCopy && c.knownVideoCopy()}) {
			continue
		}
		ready = append(ready, i)
		if opening || len(ready) >= 4 {
			break
		}
	}
	plays := func(i int) bool {
		return core.HasSilentCopy(ctx) && s.recentlyVerifiedKeys(ctx, s.allVerificationKeys(ranked[i].rel))
	}
	slices.SortStableFunc(ready, func(a, b int) int {
		switch x, y := plays(a), plays(b); {
		case x == y:
			return 0
		case x:
			return -1
		}
		return 1
	})
	for _, i := range ready {
		if attempt.Err() != nil {
			return nil
		}
		if !plays(i) && !s.canReuseAutoWinner(req.Title.Key, ranked, i, &local) {
			continue
		}
		var payload []byte
		if c := ranked[i]; hasPrepared && preparedMatchesRelease(prepared, c.rel) {
			if !s.preparedReadyValid(attempt, req.Title.Key, c.rel, prepared.NZB) {
				continue
			}
			if preparedOnly {
				return prepared
			}
			verified := s.preparedPlaybackVerified(ctx, prepared, s.allVerificationKeys(c.rel))
			ct := &local.Candidates[c.trace]
			ct.HealthChecked, ct.Healthy, ct.reusedVerified = verified, true, verified
			payload = bytes.Clone(prepared.NZB)
			if !verified && protocolOf(c.rel) == core.ProtocolUsenet && core.PlaybackAudioSearch(ctx) == nil {
				s.optimisticCheck(c.rel, payload)
			}
		} else if preparedOnly {
			return nil // Play would start another one
		} else {
			winner, data, err := s.validateCandidates(attempt, ranked[i:i+1], &local, 1)
			if err != nil || winner != 0 || attempt.Err() != nil {
				continue
			}
			ct := &local.Candidates[ranked[i].trace]
			ct.reusedVerified = ranked[i].verified && ct.HealthChecked && ct.Healthy
			payload = data
		}
		*trace = local
		trace.Discovery = append(trace.Discovery, DiscoveryTrace{Path: "ready-local", Count: len(ready)})
		res := s.acceptResolution(ctx, req.Title.Key, ranked, i, payload, trace)
		if res.SelectionDetail == "" {
			res.SelectionDetail = "Auto started the highest-ranked eligible source ready before live discovery finished"
		}
		return res
	}
	return nil
}

// readyAdmission is what a known source is judged with before it may start
// without waiting for live discovery.
type readyAdmission struct {
	selection core.SourceDecision // the request's device decision, if any
	videoOff  bool                // video conversion is off for this client
	// skipUncached skips the recent cache-miss mark: the source's payload
	// is already in hand.
	skipUncached bool
	// estimate lets an unprobed source be judged on its parsed-info
	// estimate; open still probes the actual media before delivery.
	estimate bool
	// opening takes a source that is still being opened without looking at its media.
	opening bool
}

// readyAdmits applies the conditions a known source must meet to start
// before live discovery: its ranking flags, failure and rejection marks,
// audio evidence, the profile's minimum height and the device decision.
func (s *Service) readyAdmits(ctx context.Context, req core.ResolveRequest, profile core.QualityProfile, c candidate, a readyAdmission) bool {
	if c.fallback || c.belowScore || c.identityWeak || c.identityConflict || c.audioUnverified ||
		!c.langOK || c.policy.Fallback > 0 || c.rel.OpensOnDemand() {
		return false
	}
	if s.barred(ctx, c.rel, nil) || s.rejectedAs(ctx, req.Title.Key, c.rel) ||
		s.recentlyFailedForTitle(req.Title.Key, c.rel) || (!a.skipUncached && s.recentlyUncachedTorrent(c.rel)) {
		return false
	}
	if c.audioEvidence < core.AudioUnknown || core.PlaybackAudioSearch(ctx).PrefersVerifiedAudio() && c.audioEvidence != core.AudioConfirmed {
		return false
	}
	if a.opening {
		return true
	}
	probe, ok := c.media, c.videoProbed
	if !ok && a.estimate {
		// A known-cached release can be tried before discovery using
		// its existing compatibility estimate. Open still probes the
		// actual media before choosing delivery.
		probe = estimateVariantInfo(req.Title, sizedForEpisode(c.rel), nil)
	}
	video := probe.Video()
	if video == nil || video.Codec == "" ||
		profile.MinHeight > 0 && max(video.Height, core.ResolutionTier(video.Width, video.Height)) < profile.MinHeight {
		return false
	}
	if a.selection.Decide != nil {
		d := a.selection.Decide(probe, &core.Resolution{Release: c.rel, Title: req.Title.Key})
		// An estimate can earn a ready attempt by confirming a copy.
		// Measured media can also start with an allowed encode.
		if d.Kind == "" || (a.videoOff || !ok) && d.EncodesVideo(probe) ||
			d.Kind == core.DecisionDirectPlay && !a.selection.Options.DirectPlay ||
			d.VideoCopy && d.Kind != core.DecisionDirectPlay && !a.selection.Options.DirectStream {
			return false
		}
	} else if a.videoOff && c.videoPenalty != 0 {
		return false
	}
	return true
}

// A prepared pass can bridge requests independently of the verification
// cache. An explicit Forget of its identity requires fresh evidence.
func (s *Service) preparedPlaybackVerified(ctx context.Context, prepared *core.Resolution, keys []string) bool {
	return (prepared.HealthVerified && !prepared.ResolvedAt.Before(core.HealthSince(ctx)) && !s.playbackPassForgotten(keys, prepared.ResolvedAt)) || s.recentlyVerifiedKeys(ctx, keys)
}

func preparedMatchesRelease(prepared *core.Resolution, rel core.Release) bool {
	if prepared == nil || len(prepared.NZB) == 0 {
		return false
	}
	if prepared.Release.ID != "" && prepared.Release.ID == rel.ID {
		return true
	}
	return rel.InfoHash != "" && strings.EqualFold(prepared.Release.InfoHash, rel.InfoHash)
}

// preparedReadyValid verifies that a remembered prepared release and payload
// have not been invalidated, removed, or left with an expired unverified link.
func (s *Service) preparedReadyValid(ctx context.Context, titleKey core.RatingKey, rel core.Release, payload []byte) bool {
	if len(payload) == 0 || s.barred(ctx, rel, payload) || s.rejectedFor(titleKey, rel) ||
		s.recentlyFailedForTitle(titleKey, rel) {
		return false
	}
	if title, _ := ctx.Value(observationTitleKey{}).(*core.Title); title != nil && title.Key == titleKey {
		if core.CheckPlaybackIdentity(ctx, title, rel, nil) != nil || core.CheckPlaybackIdentity(ctx, title, rel, payload) != nil {
			return false
		}
	}
	if known, key, ok := s.LookupReleaseMeta(rel.ID); ok && titleKey.Valid() &&
		(key != titleKey || known.IndexerID != rel.IndexerID ||
			known.NZBURL != rel.NZBURL || known.NZBRef != rel.NZBRef ||
			known.SourceHash != "" && rel.SourceHash != "" && known.SourceHash != rel.SourceHash) {
		return false
	}
	if vkey := vault.KeyOf(rel); vkey != "" && s.vault != nil {
		entry, err := s.vault.Entry(ctx, vkey)
		if err != nil || entry.Health == vault.HealthDead {
			return false
		}
	}
	if debrid.IsPayload(payload) {
		p, err := debrid.DecodePayload(payload)
		if err != nil {
			return false
		}
		if !p.IsDirect() && !p.IsPluginProvider() && !config.DebridKindAllowed(p.Kind) {
			return false
		}
		var expired bool
		if p.IsDirect() {
			expired = (p.URL == "" && p.Link == "") || (!p.Expires.IsZero() && !s.now().Before(p.Expires))
		} else {
			expired = p.URL == "" || (!p.Expires.IsZero() && !s.now().Before(p.Expires))
		}
		if expired {
			if s.health == nil {
				return false
			}
			ok, err := core.CheckReleaseHealth(ctx, s.health, rel.ID, payload)
			if err != nil || !ok {
				return false
			}
		}
		return true
	}
	return !s.usenetVerdictRejected(rel, payload) && s.checkReleaseChoice(ctx, rel, payload) == nil
}

// setAside says why Auto leaves rel out for now because of what an earlier
// request learned of it, or "".
func (s *Service) setAside(key core.RatingKey, rel core.Release) string {
	switch {
	case s.recentlyFailedRelease(rel), s.recentlyFailedForTitle(key, rel):
		return "not tried: it failed a moment ago"
	case s.isBadRelease(rel):
		return "not tried: marked as bad"
	case s.rejectedFor(key, rel):
		return "not tried: turned down for this title"
	case s.recentlyUncachedTorrent(rel):
		return "not tried: the provider had no cached copy a moment ago"
	}
	return ""
}

// canReuseAutoWinner checks every candidate the ready release would bypass.
// A health verdict can independently rule out a candidate, but lack of a
// cached payload or probe is no evidence that it would fail playback.
func (s *Service) canReuseAutoWinner(key core.RatingKey, ranked []candidate, index int, trace *Trace) bool {
	pick := ranked[index]
	margin := s.resolverCfg().SourceScoreMargin
	if margin <= 0 {
		margin = defaultSourceScoreMargin
	}
	for i, lead := range ranked {
		if i == index || i > index && (!sameTier(lead, pick) || lead.autoVideo != pick.autoVideo) {
			continue
		}
		// The same torrent file cannot improve on its measured copy just
		// because an unprobed listing advertises a higher resolution.
		if pick.videoProbed && !lead.videoProbed &&
			lead.rel.Protocol == core.ProtocolTorrent && pick.rel.Protocol == core.ProtocolTorrent &&
			lead.rel.InfoHash != "" && strings.EqualFold(lead.rel.InfoHash, pick.rel.InfoHash) &&
			lead.rel.SelectedFileScope() == pick.rel.SelectedFileScope() &&
			!releaseparse.TorrentNeedsFileCacheConfirmation(lead.rel) && !releaseparse.TorrentNeedsFileCacheConfirmation(pick.rel) {
			continue
		}
		ct := &trace.Candidates[lead.trace]
		if ct.Rejected && (ct.err == nil || permanentFailure(ct.err) ||
			!ct.HealthChecked && permanentGrabFailure(ct.err)) {
			continue
		}
		if why := s.setAside(key, lead.rel); why != "" {
			// A better copy that is passed over says why.
			if i < index && ct.Reason == "" {
				ct.Reason = why
			}
			continue
		}
		if i < index && s.preferredIPTV(lead.rel) && !pick.rel.IsIPTVVOD() {
			return false
		}
		if i < index && lead.autoVideo < pick.autoVideo {
			return false
		}
		if cachedUsenetPrecedes(pick, lead) && i > index {
			continue
		}
		if i < index && (!sameQuality(lead, pick) || compareQualityRanks(lead, pick) < 0 || cachedUsenetPrecedes(lead, pick)) || pick.rel.Score < lead.rel.Score-margin {
			return false
		}
	}
	return true
}
