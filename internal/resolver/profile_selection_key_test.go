package resolver

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// The selection key is taken from the configured definition before
// applying download or owner limits. Streaming caps leave the selection
// key and source policy intact. Editing the profile changes the key.
func TestSelectProfileSelectionKeyUsesDefinition(t *testing.T) {
	mkQuality := func(maxHeight int, rules []core.ReleaseRule) config.Quality {
		return config.Quality{
			Default: "Main",
			Profiles: []core.QualityProfile{{
				Name:               "Main",
				MaxHeight:          maxHeight,
				MinHeight:          720,
				AllowHDR:           true,
				AllowDolbyVision:   true,
				CustomFormatScores: map[string]int{core.AudioFormat("eac3"): 8, core.AudioFormat("aac"): 4},
				MinSizeMBPerMin:    5,
				MaxSizeMBPerMin:    150,
				ReleaseRules:       rules,
			}},
		}
	}
	tv := core.ClientCaps{MaxHeight: 2160, HDR10: true, DolbyVision: true, VideoCodecs: []string{"hevc", "h264"}}
	web := core.ClientCaps{MaxHeight: 1080, VideoCodecs: []string{"h264"}}

	pTV := SelectProfile(mkQuality(2160, nil), tv, nil)
	pWeb := SelectProfile(mkQuality(2160, nil), web, nil)
	if pTV.MaxHeight != 2160 || pWeb.MaxHeight != 2160 || !pTV.AllowHDR || !pWeb.AllowHDR {
		t.Fatalf("caps changed the source profile: tv %+v web %+v", pTV, pWeb)
	}
	if pTV.SelectionKey == "" || pTV.SelectionKey != pWeb.SelectionKey {
		t.Fatalf("SelectionKey tv %q web %q; want equal and non-empty", pTV.SelectionKey, pWeb.SelectionKey)
	}

	// Editing the configured definition (ceiling 2160 -> 1080) changes it.
	if edited := SelectProfile(mkQuality(1080, nil), tv, nil); edited.SelectionKey == pTV.SelectionKey {
		t.Fatalf("edited definition kept SelectionKey %q", edited.SelectionKey)
	}
	// Editing any other selection field (audio here) also changes it.
	q := mkQuality(2160, nil)
	q.Profiles[0].CustomFormatScores = map[string]int{core.AudioFormat("aac"): 4}
	if edited := SelectProfile(q, tv, nil); edited.SelectionKey == pTV.SelectionKey {
		t.Fatalf("audio edit kept SelectionKey %q", edited.SelectionKey)
	}
	rules := []core.ReleaseRule{{ID: "g", Name: "Group", Action: "prefer", Conditions: []core.ReleaseCondition{{Field: "group", Operator: "equals", Value: "SPARKS"}}}}
	if edited := SelectProfile(mkQuality(2160, rules), tv, nil); edited.SelectionKey == pTV.SelectionKey {
		t.Fatal("adding release rules kept the selection key")
	}
	// The profile language and the minimum custom format score are part
	// of the definition too.
	q = mkQuality(2160, nil)
	q.Profiles[0].Language = "en"
	langKey := SelectProfile(q, tv, nil).SelectionKey
	if langKey == pTV.SelectionKey {
		t.Fatal("language edit kept the selection key")
	}
	q.Profiles[0].AudioLanguageMode = core.AudioLanguageModePreferred
	if SelectProfile(q, tv, nil).SelectionKey == langKey {
		t.Fatal("audioLanguageMode edit kept the selection key")
	}
	q = mkQuality(2160, nil)
	minScore := 100
	q.Profiles[0].MinCustomFormatScore = &minScore
	if edited := SelectProfile(q, tv, nil); edited.SelectionKey == pTV.SelectionKey {
		t.Fatal("minimum score edit kept the selection key")
	}
	// When a kept copy is upgraded chooses nothing at Play.
	q = mkQuality(2160, nil)
	q.Profiles[0].Upgrade = upgradeSettings()
	if edited := SelectProfile(q, tv, nil); edited.SelectionKey != pTV.SelectionKey {
		t.Fatal("upgrade settings changed the selection key")
	}
}
