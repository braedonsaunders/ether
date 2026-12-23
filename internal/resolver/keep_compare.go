package resolver

import (
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

// withoutUpgrades is q without the settings that only matter for kept titles,
// and those settings by profile. Everything that plays reads q, so they are in
// no cache key and in no choice.
func withoutUpgrades(q config.Quality) (config.Quality, map[string]*core.ProfileUpgrade) {
	upgrades := map[string]*core.ProfileUpgrade{}
	q.Profiles = slices.Clone(q.Profiles)
	for i := range q.Profiles {
		p := &q.Profiles[i]
		if _, ok := upgrades[p.Name]; !ok { // of two with one name the first counts (core.FindProfile)
			upgrades[p.Name] = p.Upgrade
		}
		p.Upgrade = nil
	}
	return q, upgrades
}

// keepProfile is a stored profile with its upgrade settings.
func (s *Service) keepProfile(name string) (core.QualityProfile, bool) {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	p, ok := core.FindProfile(s.quality.Profiles, name)
	p.Upgrade = s.keepUpgrades[p.Name]
	return p, ok
}

// keepScale judges releases for one kept title: the rules of its profile and
// nothing that differs by viewer, device, source or moment.
type keepScale struct {
	title    *core.Title
	profile  core.QualityProfile
	scorer   *FormatScorer
	policy   *releasepolicy.Policy
	wanted   []string
	hardSubs bool // hardcoded subtitles are not simply allowed
}

func (s *Service) keepScale(t *core.Title, profile string) (keepScale, error) {
	p, ok := s.keepProfile(profile)
	if !ok {
		return keepScale{}, ErrUnknownProfile
	}
	policy, err := s.compileRules(p.ReleaseRules)
	if err != nil {
		return keepScale{}, err
	}
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return keepScale{title: t, profile: p, scorer: s.scorer, policy: policy,
		wanted: wantedAudio(p, nil, s.catalogLang), hardSubs: s.rcfg.HardSubtitles != "allow"}, s.scorerErr
}

// keepStanding is a release's place on a keepScale. Of two with nothing
// unknown, the order is step, then score, then revision.
type keepStanding struct {
	known    bool
	step     int // place in the quality order, or the height without one
	score    int
	counted  int // of score, what the profile's target counts
	revision int
	group    string
	fallback int
}

// stand reads c's name as every ranking does. The file's size counts only when
// sized; without it nothing that depends on a size does.
func (k keepScale) stand(c core.KeepCopy, sized bool) (keepStanding, error) {
	rel := core.Release{Name: c.Name, Info: releaseparse.Parse(c.Name)}
	// The size is the title's own file, not that of what it comes in.
	rel.Info.FullSeason, rel.Info.Episodes = false, nil
	low := false
	if sized {
		rel.Size = c.Size
		low = belowBitrateFloor(rel, k.title)
	}
	st := keepStanding{group: rel.Info.Group, revision: keepRevision(rel)}
	height := gradedHeight(rel.Info.Height, low)
	if order := k.profile.QualityOrder; len(order) > 0 {
		st.step = core.QualityPosition(order, rel.Info, height)
		// A name that says no source can be of a quality that is listed.
		st.known = core.ReleaseQualityName(rel.Info, height) != "" && (st.step > 0 || rel.Info.Source != core.SourceUnknown)
	} else {
		if height == 0 && rel.Info.Source == core.SourceDVD {
			height = 480
		}
		st.step = core.ResolutionTier(0, height)
		st.known = height > 0
	}
	original := titleOriginalLanguage(k.title)
	policy := k.policy.Evaluate(rel, releasepolicy.Context{OriginalLanguage: original})
	st.fallback = policy.Fallback
	if k.hardSubs && releaseparse.HardSubbed(rel.Name) {
		st.fallback += 100
	}
	score, err := scoreReleaseWith(k.scorer, rel, k.profile, core.ClientCaps{}, k.title, policy, formatFacts{lowBitrate: low, originalLanguage: original,
		viewerLanguage: matchViewerLanguageFor(rel.Info, "", k.wanted, k.profile, k.title)})
	st.score, st.counted = score.total, score.counted
	return st, err
}

// keepRevision counts how often a release was repaired: 1 as it first came, 2
// for a Proper or Repack or v2, and one more for each number after it.
func keepRevision(rel core.Release) int {
	n := max(1, rel.Info.Revision)
	if rel.Info.Proper || rel.Info.Repack {
		n = max(n, 2)
	}
	return max(n, releaseparse.RepackNumber(rel.Name)+1)
}

// upgradeUntil is the lowest step at which the profile wants no higher quality.
// none: there is no such step, as without an order and a maximum height. ok is
// false when the profile names a target that none of its qualities is.
func upgradeUntil(p core.QualityProfile) (step int, none, ok bool) {
	until := ""
	if p.Upgrade != nil {
		until = p.Upgrade.UntilQuality
	}
	if len(p.QualityOrder) == 0 {
		return p.MaxHeight, p.MaxHeight <= 0, until == ""
	}
	for i, item := range p.QualityOrder {
		if (until == "" || slices.Contains(item.Qualities, until)) && withinHeight(item, p.MaxHeight) {
			return len(p.QualityOrder) - i, false, true
		}
	}
	return 0, until == "", until == ""
}

// withinHeight reports whether a release of the item can be under the
// profile's maximum height.
func withinHeight(item core.QualityItem, maxHeight int) bool {
	return maxHeight <= 0 || slices.ContainsFunc(item.Qualities, func(q string) bool {
		_, h, _ := strings.Cut(q, "-")
		height, err := strconv.Atoi(h)
		return err == nil && height <= maxHeight
	})
}

// target is where a kept copy is with the profile's target.
func (k keepScale) target(held keepStanding) core.KeepTarget {
	step, none, ok := upgradeUntil(k.profile)
	u := k.profile.Upgrade
	switch {
	case !u.On():
		return core.KeepTarget{State: core.KeepTargetOff}
	case !ok:
		return core.KeepTarget{State: core.KeepTargetUnknown, Why: core.KeepWhyUnknownTarget}
	case !held.known:
		return core.KeepTarget{State: core.KeepTargetUnknown, Why: core.KeepWhyUnknownCopy}
	case none:
		return core.KeepTarget{State: core.KeepTargetNone}
	case held.step < step:
		return core.KeepTarget{State: core.KeepTargetBelow, Why: core.KeepWhyQuality}
	case u != nil && u.UntilScore != nil && held.counted < *u.UntilScore:
		return core.KeepTarget{State: core.KeepTargetBelow, Why: core.KeepWhyScore}
	}
	return core.KeepTarget{State: core.KeepTargetReached}
}

// better reports whether c is better than the kept copy and why. Whatever is,
// is higher in step, score and revision, in that order, so no row of
// replacements comes back to a release it left.
func (k keepScale) better(held, c keepStanding) (bool, core.KeepWhy) {
	step, none, ok := upgradeUntil(k.profile)
	u := k.profile.Upgrade
	switch {
	case !u.On():
		return false, core.KeepWhyOff
	case !ok:
		return false, core.KeepWhyUnknownTarget
	case !held.known:
		return false, core.KeepWhyUnknownCopy
	case !c.known:
		return false, core.KeepWhyUnknownCandidate
	case c.fallback > held.fallback:
		return false, core.KeepWhyReleaseRule
	case c.step < held.step:
		return false, core.KeepWhyLowerQuality
	}
	belowQuality := none || held.step < step
	if c.step > held.step {
		if !belowQuality {
			return false, core.KeepWhyAtTarget
		}
		return true, core.KeepWhyQuality
	}
	// A better score is wanted up to the profile's score, or without one for
	// as long as a better quality is.
	scoreWanted := belowQuality
	if u != nil && u.UntilScore != nil {
		scoreWanted = held.counted < *u.UntilScore
	}
	gained := c.score-held.score >= u.Gain()
	switch {
	case gained && scoreWanted:
		return true, core.KeepWhyScore
	case c.score < held.score:
		return false, core.KeepWhyLowerScore
	case c.revision > held.revision && c.group != "" && strings.EqualFold(c.group, held.group):
		return true, core.KeepWhyRevision
	case gained:
		return false, core.KeepWhyAtTarget
	case c.score > held.score:
		return false, core.KeepWhySmallGain
	}
	return false, core.KeepWhySame
}

// CompareForKeep reports whether a release is better than the copy a title is
// kept with, by the title's stored profile alone. It asks nothing and changes
// nothing. The candidate has to be one that Keep would take: what
// SearchForKeep and RankHeldForKeep rule out is not asked again here.
//
// Sizes only ever speak against a candidate, and only when both are known. If
// they could also speak for one, three releases of which one has no known size
// could replace each other in a circle.
func (s *Service) CompareForKeep(t *core.Title, profile string, held, candidate core.KeepCopy) (core.KeepComparison, error) {
	k, err := s.keepScale(t, profile)
	if err != nil {
		return core.KeepComparison{}, err
	}
	return k.compare(held, candidate)
}

func (k keepScale) compare(held, candidate core.KeepCopy) (core.KeepComparison, error) {
	h, c, err := k.both(held, candidate, false)
	if err != nil {
		return core.KeepComparison{}, err
	}
	out := core.KeepComparison{Held: k.target(h)}
	out.Better, out.Why = k.better(h, c)
	if !out.Better || held.Size <= 0 || candidate.Size <= 0 {
		return out, nil
	}
	if h, c, err = k.both(held, candidate, true); err != nil {
		return core.KeepComparison{}, err
	}
	if better, _ := k.better(h, c); !better {
		out.Better, out.Why = false, core.KeepWhySize
	}
	return out, nil
}

func (k keepScale) both(held, candidate core.KeepCopy, sized bool) (h, c keepStanding, err error) {
	if h, err = k.stand(held, sized); err == nil {
		c, err = k.stand(candidate, sized)
	}
	return h, c, err
}

// KeepTargetFor is where a kept copy is with its profile's target.
func (s *Service) KeepTargetFor(t *core.Title, profile string, held core.KeepCopy) (core.KeepTarget, error) {
	k, err := s.keepScale(t, profile)
	if errors.Is(err, ErrUnknownProfile) {
		return core.KeepTarget{State: core.KeepTargetUnknown, Why: core.KeepWhyUnknownProfile}, nil
	}
	if err != nil {
		return core.KeepTarget{}, err
	}
	st, err := k.stand(held, false)
	if err != nil {
		return core.KeepTarget{}, err
	}
	return k.target(st), nil
}

// keptCutoffQuality is the quality line for playing a kept copy without a
// search, with p the keep's own profile (keepProfile): a copy at the quality
// its upgrades stop at is good enough, and so is any while the profile
// upgrades nothing. vaultCutoffQuality is the line for every other copy.
func keptCutoffQuality(c candidate, p core.QualityProfile) bool {
	if !p.Upgrade.On() {
		return true
	}
	step, none, ok := upgradeUntil(p)
	if !ok || none {
		return vaultCutoffQuality(c, p)
	}
	if len(p.QualityOrder) == 0 {
		return c.keys.height >= step
	}
	return c.keys.position >= step
}
