package resolver

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// keepRulesMark begins every answer of KeepRules. It says how the rest was made: whoever changes
// what goes in, or how that is written, counts it up. Keep takes an answer with another mark for
// one that it does not know, and so searches for nothing anew because of an update
// (keep.Store.SetRules).
const keepRulesMark = "1:"

// KeepRules names, for each profile, the rules that a search for a title kept with it goes by. Two
// profiles that choose alike have the same, also under other names, and so has one that was
// renamed. It covers what a release is chosen by: qualities, sizes, languages, scores with the
// definitions of their custom formats, release rules, plugin steps and where releases may come
// from. It leaves out what only people read, what is switched off, where an imported profile is
// from, and when a copy is replaced. "" is a profile that scores a custom format whose definition
// is missing: what it chooses then is not what its owner means.
func (s *Service) KeepRules() map[string]string {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	if s.keepRules == nil {
		return nil
	}
	return s.keepRules()
}

// rulesNames is KeepRules for these settings, made when somebody asks.
func rulesNames(profiles []core.QualityProfile, formats []core.CustomFormat) func() map[string]string {
	return sync.OnceValue(func() map[string]string {
		of := make(map[string]string, len(profiles))
		for _, p := range profiles {
			if _, there := of[p.Name]; !there { // as core.FindProfile
				of[p.Name] = rulesName(p, formats)
			}
		}
		return of
	})
}

// rulesName is that for the profile p with these definitions.
func rulesName(p core.QualityProfile, formats []core.CustomFormat) string {
	p.Name, p.Import, p.Upgrade = "", nil, nil
	if p.Sources.Limits() {
		p.Sources = p.Sources.Clone()
		p.Sources.Indexers = asSet(p.Sources.Indexers)
	} else {
		p.Sources = nil
	}
	p.AllowedQualities = asSet(p.AllowedQualities)
	p.QualityOrder = slices.Clone(p.QualityOrder)
	for i, item := range p.QualityOrder { // those of one item are equal
		p.QualityOrder[i] = core.QualityItem{Qualities: asSet(item.Qualities)}
	}
	// What is written out as what it is anyway is as if it were not there.
	if len(p.PreferredLanguages) == 0 {
		p.PreferredLanguages = nil
	}
	specific, every := profileLanguageMode(p)
	switch {
	case every:
		p.Language = core.ProfileLanguageAny
	case strings.EqualFold(strings.TrimSpace(p.Language), core.ProfileLanguageOriginal):
		p.Language = core.ProfileLanguageOriginal // more than none (movieTargetLanguages, releasepolicy.PrefersOriginalAudio)
	default:
		p.Language = specific
	}
	if p.AudioLanguageMode = p.EffectiveAudioLanguageMode(); specific == "" || p.AudioLanguageMode == core.AudioLanguageModeRequired {
		p.AudioLanguageMode = ""
	}
	if p.ThreeDMode = releaseparse.EffectiveThreeDMode(p.ThreeDMode, core.ClientCaps{}); p.ThreeDMode == core.ThreeDOff {
		p.ThreeDMode = ""
	}
	least, most := p.SizeBoundsFor(&core.Title{Type: core.TypeEpisode})
	if p.EpisodeMinSizeMBPerMin = least; least == p.MinSizeMBPerMin {
		p.EpisodeMinSizeMBPerMin = 0
	}
	if p.EpisodeMaxSizeMBPerMin = most; most == p.MaxSizeMBPerMin {
		p.EpisodeMaxSizeMBPerMin = 0
	}

	var rules []core.ReleaseRule
	scores := map[string]int{}
	for _, r := range p.ReleaseRules {
		if r.Disabled {
			continue
		}
		if r.Name = ""; r.Match == "all" {
			r.Match = ""
		}
		r.Conditions, r.Unless, r.Fallback = inAnyOrder(r.Conditions), inAnyOrder(r.Unless), inAnyOrder(r.Fallback)
		rules = append(rules, r)
		scores[core.RuleFormatPrefix+r.ID] = 0
	}
	p.ReleaseRules = rules
	for id, score := range p.CustomFormatScores {
		if _, there := scores[id]; score != 0 && (there || !strings.HasPrefix(id, core.RuleFormatPrefix)) {
			scores[id] = score
		}
	}
	maps.DeleteFunc(scores, func(_ string, score int) bool { return score == 0 }) // as one that is not listed
	p.CustomFormatScores = scores
	steps := map[string]any{}
	for id, settings := range p.PluginScores {
		steps[id] = plainJSON(settings)
	}
	p.PluginScores = nil

	type spec struct {
		Implementation   string
		Negate, Required bool
		Fields           map[string]any
	}
	type format struct {
		ID, App string
		Specs   []spec
	}
	defined := map[string]format{}
	for _, f := range formats {
		if scores[formatID(f)] == 0 {
			continue
		}
		out := format{ID: formatID(f), App: cmp.Or(f.App, AppRadarr)}
		for _, c := range f.Specifications {
			fields := map[string]any{}
			for name, value := range c.Fields {
				fields[name] = plainJSON(value)
			}
			out.Specs = append(out.Specs, spec{c.Implementation, c.Negate, c.Required, fields})
		}
		out.Specs = inAnyOrder(out.Specs)
		defined[out.ID] = out
	}
	for id := range scores {
		if _, there := defined[id]; !there && core.CountsTowardMinimum(id) { // no built-in one, rule or plugin
			return ""
		}
	}

	b, err := json.Marshal([]any{p, steps, defined})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return keepRulesMark + hex.EncodeToString(sum[:])[:16]
}

// asSet is a list in which neither the order nor how often something is there says anything.
func asSet(of []string) []string { return slices.Compact(slices.Sorted(slices.Values(of))) }

// inAnyOrder is that for conditions, by how they are written.
func inAnyOrder[T any](of []T) []T {
	written := func(v T) string { b, _ := json.Marshal(v); return string(b) }
	return slices.SortedFunc(slices.Values(of), func(a, b T) int { return strings.Compare(written(a), written(b)) })
}

// plainJSON is a value as it is written always, whatever its spaces and the order of its names:
// a save of the settings can change these.
func plainJSON(raw json.RawMessage) any {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return string(raw)
	}
	return v
}
