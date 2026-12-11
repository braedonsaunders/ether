package resolver

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

type cacheAutoKey struct{}

const maxCachePeers = 16

func (s *Service) SetLocalCacheStates(fn func(context.Context, []string) map[string]core.ReleaseCacheState) {
	s.cfgMu.Lock()
	s.localCacheStates = fn
	s.cfgMu.Unlock()
}

// preferCachedUsenetPeers breaks a tie at the front of the Auto slate after
// the profile and device have ordered it. It never promotes across another
// protocol, a user preference, or a different quality.
func (s *Service) preferCachedUsenetPeers(ctx context.Context, req core.ResolveRequest, cands []candidate) {
	if ctx.Value(cacheAutoKey{}) == nil || !core.IsAutoVersionSelector(req.Prefer) || len(cands) == 0 {
		return
	}
	for i := range cands {
		cands[i].cacheTier = 0
	}
	lead := cands[0]
	if !cacheUsenetEligible(lead) {
		return
	}
	end := 1
	for end < min(len(cands), maxCachePeers) && cacheUsenetPeer(lead, cands[end]) {
		end++
	}
	if end < 2 {
		return
	}
	s.cfgMu.RLock()
	load := s.localCacheStates
	s.cfgMu.RUnlock()
	if load == nil {
		return
	}
	ids := make([]string, end)
	for i, c := range cands[:end] {
		ids[i] = c.rel.ID
	}
	// The shared index can sit on another node. Ranking can proceed without
	// its answer, and never waits for the cache to index or open media.
	slices.Sort(ids)
	key, _ := json.Marshal(ids)
	states, _ := reqmemo.Do(ctx, "resolver:disk-cache:"+string(key), func() (map[string]core.ReleaseCacheState, error) {
		readCtx, cancel := context.WithTimeout(ctx, 15*time.Millisecond)
		defer cancel()
		return load(readCtx, ids), readCtx.Err()
	})
	newest, tied := -1, false
	var lastPlayed time.Time
	for i := range cands[:end] {
		state := states[cands[i].rel.ID]
		switch {
		case core.CacheComplete(state.Bytes, state.Size):
			cands[i].cacheTier = 2
		case state.Bytes <= 0 || state.LastPlayed.IsZero():
		case state.LastPlayed.After(lastPlayed):
			newest, lastPlayed, tied = i, state.LastPlayed, false
		case state.LastPlayed.Equal(lastPlayed):
			tied = true
		}
	}
	if newest >= 0 && !tied {
		cands[newest].cacheTier = 1
	}
	slices.SortStableFunc(cands[:end], func(a, b candidate) int { return b.cacheTier - a.cacheTier })
}

func cacheUsenetEligible(c candidate) bool {
	return c.rel.ID != "" && c.rel.Protocol == core.ProtocolUsenet && !c.keys.pack &&
		!c.rel.UsenetEpisodePack() && !c.rel.OpensOnDemand() && !c.identityWeak && !c.identityConflict &&
		!c.localFirst && !c.audioUnverified && c.langOK && !c.belowScore && !c.fallback &&
		c.policy.Fallback == 0 && c.keys.addonOrder == 0
}

func cacheUsenetPeer(lead, c candidate) bool {
	return cacheUsenetEligible(lead) && cacheUsenetEligible(c) && sameQuality(lead, c) &&
		lead.keys.height == c.keys.height && lead.keys.revision == c.keys.revision &&
		lead.keys.priority == c.keys.priority && lead.rel.Score == c.rel.Score && lead.cf == c.cf &&
		lead.rel.Info.Edition == c.rel.Info.Edition && lead.rel.Info.VideoCodec == c.rel.Info.VideoCodec &&
		lead.audio == c.audio && lead.videoProbed == c.videoProbed && lead.bandwidth == c.bandwidth &&
		lead.delivery == c.delivery && lead.deliveryDemotion == c.deliveryDemotion &&
		lead.hasViewerSubtitles == c.hasViewerSubtitles && lead.sourcePreferred == c.sourcePreferred
}

// cachedUsenetPrecedes protects the cache tie-break during ready-source reuse
// without changing the existing races between different kinds of source.
func cachedUsenetPrecedes(lead, backup candidate) bool {
	return lead.cacheTier > backup.cacheTier && cacheUsenetPeer(lead, backup)
}
