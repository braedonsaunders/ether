package resolver

import (
	"slices"
	"sort"

	"github.com/braedonsaunders/ether/internal/core"
)

// Bandwidth fit precedes remembered availability and soft quality preferences.
// Reserve 10% above the file average for variable-rate peaks. Unknown size or
// duration is not a rejection; the probe and transcode decision still apply.
func sourceBandwidthFit(r core.Release, caps core.ClientCaps, title *core.Title) int {
	if caps.PreloadsChannelSource() {
		caps.MaxBitrateKbps = caps.QualityRuleMaxBitrateKbps
	}
	if caps.MaxBitrateKbps <= 0 || r.Size <= 0 || title == nil || title.Runtime <= 0 {
		return 0
	}
	average := float64(r.Size) * 8 / title.Runtime.Seconds() / 1000
	if average*1.1 <= float64(caps.MaxBitrateKbps) {
		return 1
	}
	return -1
}

// preferFittingCopies puts, among copies of one height that nothing ahead of
// the connection fit tells apart, those the player takes in comfortably first
// (SameHeightBitrateKbps). They only trade places with each other, so the guess
// never costs height. keep holds its place.
func preferFittingCopies(cands []candidate, keep string) {
	if !slices.ContainsFunc(cands, func(c candidate) bool { return c.overPreferred }) {
		return
	}
	done := make([]bool, len(cands))
	for i := range cands {
		if done[i] || cands[i].rel.ID == keep {
			continue
		}
		var slots []int
		var group []candidate
		for j := i; j < len(cands); j++ {
			if !done[j] && cands[j].rel.ID != keep && onlyFitMayTellApart(cands[i], cands[j]) {
				done[j] = true
				slots, group = append(slots, j), append(group, cands[j])
			}
		}
		slices.SortStableFunc(group, func(a, b candidate) int {
			switch {
			case a.overPreferred == b.overPreferred:
				return 0
			case a.overPreferred:
				return 1
			}
			return -1
		})
		for k, j := range slots {
			cands[j] = group[k]
		}
	}
}

// onlyFitMayTellApart reports two copies of one height that are alike in all
// that ranks ahead of the connection fit.
func onlyFitMayTellApart(a, b candidate) bool {
	return a.keys.height == b.keys.height && a.rel.Info.ResolutionTier() == b.rel.Info.ResolutionTier() &&
		a.localFirst == b.localFirst && a.identityWeak == b.identityWeak && a.identityConflict == b.identityConflict &&
		a.yearGuessed == b.yearGuessed && a.loose == b.loose && a.behind == b.behind &&
		a.audioUnverified == b.audioUnverified && a.audioKnownWrong == b.audioKnownWrong &&
		a.audioEvidenceRank() == b.audioEvidenceRank() && a.trackPreference == b.trackPreference && a.langOK == b.langOK &&
		compareRequiredAudio(a, b) == 0 && compareFallbackRanks(a, b) == 0 && a.bandwidth == b.bandwidth
}

func (c candidate) knownVideoCopy() bool {
	return c.videoPenalty == 0 && (c.videoProbed || c.rel.Info.VideoCodec != "")
}

func favorRequestedSource(cands []candidate, caps core.ClientCaps) {
	if caps.NoDeviceFit {
		return
	}
	if !caps.PreloadsChannelSource() && caps.MaxBitrateKbps > 0 && !caps.DefaultRemoteBitrate {
		hd := func(c candidate) bool {
			return c.rel.Info.Height >= 720 && !c.identityWeak && !c.identityConflict && !c.starved && !c.belowScore
		}
		cleanHD := func(c candidate) bool { return hd(c) && !c.audioUnverified && c.langOK }
		fitsCap := func(c candidate) bool { return cleanHD(c) && c.bandwidth > 0 }
		// A below-floor copy fits only when no copy that meets the floor does,
		// counting one whose audio is still unconfirmed.
		if slices.ContainsFunc(cands, func(c candidate) bool {
			return (fitsCap(c) || c.audioUnverified && hd(c) && c.bandwidth > 0) && !c.fallback
		}) {
			plain := fitsCap
			fitsCap = func(c candidate) bool { return plain(c) && !c.fallback }
		}
		if slices.ContainsFunc(cands, fitsCap) {
			promoteRequestedSource(cands, fitsCap, func(c candidate) bool { return c.bandwidth <= 0 || c.fallback })
		} else if caps.MaxBitrateKbps <= 12000 && !slices.ContainsFunc(cands, func(c candidate) bool { return c.bandwidth > 0 }) {
			waiting := slices.ContainsFunc(cands, func(c candidate) bool {
				return c.audioUnverified && !c.fallback && hd(c) && c.rel.Info.Height <= 1080
			})
			hd1080 := func(c candidate) bool { return cleanHD(c) && c.rel.Info.Height <= 1080 && !(c.fallback && waiting) }
			promoteRequestedSource(cands, hd1080, func(c candidate) bool { return c.rel.Info.Height > 1080 })
		}
	}
	// A quality change may prefer a known HD source that saves decoding work.
	// This is a soft preference: never promote unknown/SD, ambiguous, starved,
	// wrong-audio or below-score sources, and never discard a healthy fallback.
	if caps.PreferredSourceHeight >= 720 {
		sized := func(c candidate) bool {
			return c.rel.Info.Height >= 720 && c.rel.Info.Height <= caps.PreferredSourceHeight && !c.identityWeak && !c.identityConflict && !c.starved && !c.belowScore
		}
		suitable := func(c candidate) bool { return sized(c) && !c.audioUnverified && !c.audioKnownWrong && c.langOK }
		nonFallbackSuitable := slices.ContainsFunc(cands, func(c candidate) bool {
			return (suitable(c) || c.audioUnverified && sized(c)) && !c.fallback
		})
		rank := func(c candidate) int {
			if c.fallback && nonFallbackSuitable {
				return 3
			}
			if !suitable(c) {
				return 2
			}
			if !c.knownVideoCopy() {
				return 1
			}
			return 0
		}
		sort.SliceStable(cands, func(i, j int) bool { return rank(cands[i]) < rank(cands[j]) })
	}
}

// Move eligible releases ahead of the first release they can overtake,
// keeping both groups in their original order.
func promoteRequestedSource(cands []candidate, promote, overtake func(candidate) bool) {
	if first := slices.IndexFunc(cands, overtake); first >= 0 {
		tail := cands[first:]
		sort.SliceStable(tail, func(i, j int) bool {
			return promote(tail[i]) && !promote(tail[j])
		})
	}
}

// sourceSizeFit uses probed geometry when available and the release's tagged
// resolution for ranking otherwise. The playback planner checks actual dimensions.
func sourceSizeFit(rel core.Release, media core.MediaInfo, maxWidth, maxHeight int) int {
	if maxWidth <= 0 && maxHeight <= 0 {
		return 0
	}
	height := rel.Info.Height
	width := variantWidth(height)
	if video := media.Video(); !media.Estimated && video != nil {
		displayWidth, _ := core.DisplayVideoSize(video)
		width, height = max(video.Width, displayWidth), video.Height
	}
	switch {
	case maxWidth > 0 && width > maxWidth, maxHeight > 0 && height > maxHeight:
		return -1
	case maxWidth > 0 && width <= 0, maxHeight > 0 && height <= 0:
		return 0
	default:
		return 1
	}
}

// Keep owner and audio preferences in their existing slots. Among otherwise
// eligible releases, a known fitting size takes precedence over bandwidth.
func favorSourceSize(cands []candidate) {
	if !slices.ContainsFunc(cands, func(c candidate) bool { return c.sizeFit > 0 }) {
		return
	}
	var slots []int
	var ranked []candidate
	for i, c := range cands {
		if c.sizeFit == 0 || c.localFirst || c.identityWeak || c.identityConflict ||
			c.audioUnverified || c.audioKnownWrong || c.starved || c.belowScore || !c.langOK {
			continue
		}
		slots = append(slots, i)
		ranked = append(ranked, c)
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].sizeFit > ranked[j].sizeFit })
	for i, slot := range slots {
		cands[slot] = ranked[i]
	}
}
