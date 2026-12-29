package releasepolicy

import (
	"encoding/json"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

// Sources is who may serve under a quality profile and these further limits.
// Release rules count where they leave a source out whatever it lists: a rule that
// requires or avoids, about nothing but protocol and indexer, without an exception
// or a fallback. Every other rule needs the release to be judged.
func Sources(profile core.QualityProfile, limits ...*core.ReleaseSources) *core.SourcePolicy {
	var plain []core.ReleaseRule
	for _, r := range profile.ReleaseRules {
		if !r.Disabled && (r.Action == "require" || r.Action == "avoid") && len(r.Unless) == 0 && len(r.Fallback) == 0 &&
			!slices.ContainsFunc(r.Conditions, func(c core.ReleaseCondition) bool { return c.Field != "protocol" && c.Field != "indexer" }) {
			plain = append(plain, core.ReleaseRule{ID: r.ID, Name: r.Name, Action: r.Action, Match: r.Match, Conditions: r.Conditions})
		}
	}
	limits = append([]*core.ReleaseSources{profile.Sources}, limits...)
	policy, err := Compile(plain)
	if err != nil || len(plain) == 0 {
		return core.NewSourcePolicy(nil, "", limits...)
	}
	key, _ := json.Marshal(plain)
	return core.NewSourcePolicy(func(s core.IndexerSource) bool {
		for _, r := range policy.rules {
			state := group(r.conditions, r.source.Match, core.Release{Indexer: s.Name, Protocol: s.Protocol}, Context{})
			if r.source.Action == "require" && state == Miss || r.source.Action == "avoid" && state == Match {
				return true
			}
		}
		return false
	}, string(key), limits...)
}
