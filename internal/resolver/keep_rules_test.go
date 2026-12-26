package resolver

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func ruledConfig() config.Config {
	least, most := 10, 2
	var c config.Config
	c.Quality.Profiles = []core.QualityProfile{{
		Name: "HD", MaxHeight: 1080, MinHeight: 720, AllowHDR: true, MinSizeMBPerMin: 2, MaxSizeMBPerMin: 90,
		PreferredLanguages: []string{}, Language: "original",
		AllowedQualities:       []string{"webdl-1080", "bluray-1080"},
		QualityOrder:           []core.QualityItem{{Name: "WEB", Qualities: []string{"webdl-1080", "webrip-1080"}}, {Qualities: []string{"bluray-1080"}}},
		CustomFormatScores:     map[string]int{"good": 50, "rule:r1": 5, "rule:off": 7, "unscored": 0},
		MinCustomFormatScore:   &least,
		ReleaseRules:           []core.ReleaseRule{{ID: "r1", Name: "Prefers", Action: "prefer", Conditions: []core.ReleaseCondition{{Field: "name", Operator: "contains", Value: "x"}, {Field: "name", Operator: "contains", Value: "a"}}}, {ID: "off", Name: "Is off", Action: "prefer", Disabled: true}},
		PluginScores:           map[string]json.RawMessage{"plugin:one": json.RawMessage(`{"a": 1, "b": [2]}`)},
		Sources:                &core.ReleaseSources{Indexers: []string{"one", "two"}},
		Upgrade:                &core.ProfileUpgrade{},
		Import:                 &core.ProfileImport{Source: "trash", Profile: "p"},
		EpisodeMinSizeMBPerMin: float64(most),
	}, {Name: "Other", MaxHeight: 2160}}
	c.Resolver.CustomFormats = []core.CustomFormat{
		{ID: "good", Name: "Good", Specifications: []core.FormatSpecification{
			{Name: "s", Implementation: "ReleaseTitleSpecification", Fields: map[string]json.RawMessage{"value": json.RawMessage(`"good"`)}},
			{Name: "t", Implementation: "ReleaseTitleSpecification", Fields: map[string]json.RawMessage{"value": json.RawMessage(`"best"`)}},
		}},
		{ID: "unscored", Name: "Unscored", Specifications: []core.FormatSpecification{{Name: "s", Implementation: "ReleaseTitleSpecification", Fields: map[string]json.RawMessage{"value": json.RawMessage(`"u"`)}}}},
	}
	return c
}

// Which edits of the settings are other rules for a kept title, and which are not.
func TestKeepRulesOfAProfile(t *testing.T) {
	asJSON := func(v any) []byte {
		b, err := json.MarshalIndent(v, "", "\t")
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	of := func(c config.Config, name string) string {
		var s Service
		q, _ := withoutUpgrades(c.Quality)
		s.keepRules = rulesNames(q.Profiles, c.Resolver.CustomFormats)
		return s.KeepRules()[name]
	}
	was := of(ruledConfig(), "HD")
	// If this fails, titles that have stopped look on every server as if their profile had been
	// edited. Unless that is meant, count keepRulesMark up.
	if was != "1:988afc3d8ac49683" {
		t.Errorf("the rules are called %q", was)
	}
	if got := of(ruledConfig(), "Nobody"); got != "" {
		t.Errorf("of no profile: %q", got)
	}
	for _, tc := range []struct {
		name  string
		other bool
		edit  func(*config.Config, *core.QualityProfile)
	}{
		{"nothing", false, func(*config.Config, *core.QualityProfile) {}},
		{"saved and read again", false, func(c *config.Config, _ *core.QualityProfile) {
			b := asJSON(c)
			*c = config.Config{}
			if err := json.Unmarshal(b, c); err != nil {
				t.Fatal(err)
			}
		}},
		{"another order of names in a plugin's settings", false, func(_ *config.Config, p *core.QualityProfile) {
			p.PluginScores["plugin:one"] = json.RawMessage(`{"b":[2],"a":1}`)
		}},
		{"no languages instead of an empty list", false, func(_ *config.Config, p *core.QualityProfile) { p.PreferredLanguages = nil }},
		{"names of rules, groups and formats", false, func(c *config.Config, p *core.QualityProfile) {
			p.ReleaseRules[0].Name, p.QualityOrder[0].Name = "x", "y"
			c.Resolver.CustomFormats[0].Name, c.Resolver.CustomFormats[0].Specifications[0].Name = "z", "z"
		}},
		{"a rule that is off, and its score", false, func(_ *config.Config, p *core.QualityProfile) {
			p.ReleaseRules = p.ReleaseRules[:1]
			delete(p.CustomFormatScores, "rule:off")
		}},
		{"a format that no score is for", false, func(c *config.Config, p *core.QualityProfile) {
			c.Resolver.CustomFormats = c.Resolver.CustomFormats[:1]
			delete(p.CustomFormatScores, "unscored")
		}},
		{"the order of formats and of indexers", false, func(c *config.Config, p *core.QualityProfile) {
			slices.Reverse(c.Resolver.CustomFormats)
			slices.Reverse(p.Sources.Indexers)
		}},
		{"a sync that brought nothing", false, func(c *config.Config, p *core.QualityProfile) {
			p.Import.SyncedAt = time.Unix(1, 0)
			c.Resolver.CustomFormats[0].Scores, c.Resolver.CustomFormats[0].ManagedBy = map[string]int{"default": 9}, "trash:radarr"
		}},
		{"when copies are replaced", false, func(_ *config.Config, p *core.QualityProfile) { p.Upgrade = nil }},
		{"the order of qualities that are equal", false, func(_ *config.Config, p *core.QualityProfile) { slices.Reverse(p.QualityOrder[0].Qualities) }},
		{"the order of the allowed qualities", false, func(_ *config.Config, p *core.QualityProfile) { slices.Reverse(p.AllowedQualities) }},
		{"one of them twice", false, func(_ *config.Config, p *core.QualityProfile) {
			p.AllowedQualities = append(p.AllowedQualities, p.AllowedQualities[0])
		}},
		{"the order of a format's conditions", false, func(c *config.Config, _ *core.QualityProfile) {
			slices.Reverse(c.Resolver.CustomFormats[0].Specifications)
		}},
		{"the order of a rule's conditions", false, func(_ *config.Config, p *core.QualityProfile) { slices.Reverse(p.ReleaseRules[0].Conditions) }},
		{"a rule for all its conditions says so", false, func(_ *config.Config, p *core.QualityProfile) { p.ReleaseRules[0].Match = "all" }},
		{"a score for no rule", false, func(_ *config.Config, p *core.QualityProfile) { p.CustomFormatScores["rule:gone"] = 9 }},
		{"no 3D says so", false, func(_ *config.Config, p *core.QualityProfile) { p.ThreeDMode = core.ThreeDOff }},
		{"a mode for the one language, and there is none", false, func(_ *config.Config, p *core.QualityProfile) {
			p.AudioLanguageMode = core.AudioLanguageModePreferred
		}},
		{"episodes have the sizes of films, and say so", false, func(_ *config.Config, p *core.QualityProfile) {
			p.EpisodeMaxSizeMBPerMin = p.MaxSizeMBPerMin
		}},
		{"where releases may come from says nothing", true, func(_ *config.Config, p *core.QualityProfile) { p.Sources = &core.ReleaseSources{} }},
		{"another profile", false, func(c *config.Config, _ *core.QualityProfile) { c.Quality.Profiles[1].MaxHeight = 720 }},
		{"an indexer", false, func(c *config.Config, _ *core.QualityProfile) {
			c.Indexers = append(c.Indexers, config.Indexer{ID: "three"})
		}},

		{"the height", true, func(_ *config.Config, p *core.QualityProfile) { p.MinHeight = 480 }},
		{"a size", true, func(_ *config.Config, p *core.QualityProfile) { p.MaxSizeMBPerMin = 100 }},
		{"HDR", true, func(_ *config.Config, p *core.QualityProfile) { p.AllowHDR = false }},
		{"Dolby Vision", true, func(_ *config.Config, p *core.QualityProfile) { p.AllowDolbyVision = true }},
		{"3D", true, func(_ *config.Config, p *core.QualityProfile) { p.ThreeDMode = core.ThreeDRequire }},
		{"cinema copies", true, func(_ *config.Config, p *core.QualityProfile) { p.AllowCam = true }},
		{"the language", true, func(_ *config.Config, p *core.QualityProfile) { p.Language = "de" }},
		{"a quality less", true, func(_ *config.Config, p *core.QualityProfile) { p.AllowedQualities = nil }},
		{"the order of qualities", true, func(_ *config.Config, p *core.QualityProfile) { slices.Reverse(p.QualityOrder) }},
		{"a score", true, func(_ *config.Config, p *core.QualityProfile) { p.CustomFormatScores["good"] = 51 }},
		{"the least score", true, func(_ *config.Config, p *core.QualityProfile) { p.MinCustomFormatScore = nil }},
		{"a format gets a score", true, func(_ *config.Config, p *core.QualityProfile) { p.CustomFormatScores["unscored"] = 1 }},
		{"what a format is", true, func(c *config.Config, _ *core.QualityProfile) {
			c.Resolver.CustomFormats[0].Specifications[0].Fields["value"] = json.RawMessage(`"better"`)
		}},
		{"a condition is turned round", true, func(c *config.Config, _ *core.QualityProfile) {
			c.Resolver.CustomFormats[0].Specifications[0].Negate = true
		}},
		{"a rule", true, func(_ *config.Config, p *core.QualityProfile) { p.ReleaseRules[0].Action = "require" }},
		{"a rule is switched on", true, func(_ *config.Config, p *core.QualityProfile) { p.ReleaseRules[1].Disabled = false }},
		{"a plugin's settings", true, func(_ *config.Config, p *core.QualityProfile) {
			p.PluginScores["plugin:one"] = json.RawMessage(`{"a":2,"b":[2]}`)
		}},
		{"where releases may come from", true, func(_ *config.Config, p *core.QualityProfile) { p.Sources.From = core.SourcesUsenet }},
		{"an indexer less", true, func(_ *config.Config, p *core.QualityProfile) { p.Sources.Indexers = []string{"one"} }},
		{"from everywhere", true, func(_ *config.Config, p *core.QualityProfile) { p.Sources = nil }},
	} {
		c := ruledConfig()
		if tc.edit(&c, &c.Quality.Profiles[0]); (of(c, "HD") != was) != tc.other {
			t.Errorf("%s: other rules %t, want %t", tc.name, !tc.other, tc.other)
		}
	}
	// Where a language is named, "required" is what is meant without a word. A title's original
	// language is not: it goes before that of the server, which without a language comes first.
	language := func(name, mode string) string {
		c := ruledConfig()
		c.Quality.Profiles[0].Language, c.Quality.Profiles[0].AudioLanguageMode = name, mode
		return of(c, "HD")
	}
	for _, tc := range []struct {
		a, b  string
		alike bool
	}{
		{language("de", ""), language("German", core.AudioLanguageModeRequired), true},
		{language("de", ""), language("de", core.AudioLanguageModePreferred), false},
		{language("de", ""), language("fr", ""), false},
		{language("any", ""), language("ANY", core.AudioLanguageModePreferred), true},
		{language("", ""), language("no such language", ""), true},
		{language("", ""), language("original", ""), false},
		{language("", ""), language("any", ""), false},
	} {
		if (tc.a == tc.b) != tc.alike {
			t.Errorf("%s and %s: alike %t, want %t", tc.a, tc.b, !tc.alike, tc.alike)
		}
	}
	// What a scored format is has to be known, else nobody can say what the rules are.
	c := ruledConfig()
	if c.Resolver.CustomFormats = nil; of(c, "HD") != "" || of(c, "Other") == "" {
		t.Errorf("without its formats: %q, and another profile %q", of(c, "HD"), of(c, "Other"))
	}
	c = ruledConfig()
	if c.Quality.Profiles[0].Name = "Films"; of(c, "Films") != was {
		t.Error("a new name is other rules")
	}
	// Naming them changes nothing in the settings.
	c = ruledConfig()
	of(c, "HD")
	if before, after := string(asJSON(ruledConfig())), string(asJSON(c)); before != after {
		t.Errorf("the settings are changed:\n%s\n%s", before, after)
	}
	if !strings.HasPrefix(was, keepRulesMark) {
		t.Errorf("%q has no mark", was)
	}
}
