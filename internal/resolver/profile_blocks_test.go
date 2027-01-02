package resolver

import (
	"maps"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

func TestSelectedProfileKeepsReleaseBlocks(t *testing.T) {
	hdtv, web, rip, disc := core.SourceFormat(core.SourceHDTV), core.SourceFormat(core.SourceWEBDL), core.SourceFormat(core.SourceWEBRip), core.SourceFormat(core.SourceBluRay)
	dts := core.AudioFormat("dts")
	for _, tc := range []struct {
		name   string
		scores map[string]int
		stereo bool
	}{
		{"HDTV", map[string]int{hdtv: -10000}, false},
		{"two blocks", map[string]int{hdtv: -10001, rip: -12000}, false},
		{"stereo", map[string]int{dts: -10000, core.AudioFormat("truehd"): 20}, true},
		{"beta.1 order", map[string]int{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scores := maps.Clone(tc.scores)
			q := config.Quality{Default: "phone", Profiles: []core.QualityProfile{{Name: "phone", CustomFormatScores: scores}}, DefaultLimits: config.QualityLimits{StereoAudio: tc.stereo}}
			caps := core.ClientCaps{Product: "Plex for iOS", Platform: "iOS", Download: !tc.stereo, AudioCodecs: []string{"aac", "dts", "truehd"}}
			p := SelectProfile(q, caps, nil)
			if !maps.Equal(tc.scores, scores) {
				t.Fatal("configured scores changed")
			}
			check := func(info core.ReleaseInfo, id string) {
				t.Helper()
				blocked := false
				sc, err := scoreReleaseWith(nil, core.Release{Info: info}, p, caps, nil, releasepolicy.Result{}, formatFacts{})
				if err != nil {
					t.Fatal(err)
				}
				for _, match := range sc.matches {
					if core.FormatBlocksRelease(match.ID, match.Score) {
						blocked = true
					}
				}
				if blocked != core.FormatBlocksRelease(id, tc.scores[id]) || blocked && p.CustomFormatScores[id] != tc.scores[id] {
					t.Errorf("%s: configured %d, effective %d, blocked %t", id, tc.scores[id], p.CustomFormatScores[id], blocked)
				}
			}
			if tc.stereo {
				check(core.ReleaseInfo{AudioCodec: "dts"}, dts)
				if _, ok := p.CustomFormatScores[core.AudioFormat("truehd")]; ok {
					t.Fatal("stereo kept surround preference")
				}
				return
			}
			for _, src := range core.FormatSources {
				check(core.ReleaseInfo{Source: src}, core.SourceFormat(src))
			}
			if len(scores) == 0 {
				want := map[string]int{web: 40, rip: 30, disc: 20, hdtv: 10, core.CodecFormat("h264"): 12, core.CodecFormat("hevc"): 6, core.AudioFormat("aac"): 12, core.AudioFormat("eac3"): 8, core.AudioFormat("ac3"): 4}
				for _, id := range core.FormatSources {
					want[core.SourceFormat(id)] += 0
				}
				for _, id := range core.FormatCodecs {
					want[core.CodecFormat(id)] += 0
				}
				for _, id := range core.FormatAudioCodecs {
					want[core.AudioFormat(id)] += 0
				}
				if !maps.Equal(want, p.CustomFormatScores) {
					t.Fatalf("beta.1 scores %v, got %v", want, p.CustomFormatScores)
				}
			}
		})
	}
}

func TestSelectedProfileKeepsRevisionBlock(t *testing.T) {
	scorer, err := NewFormatScorer(parityFormats(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, weight := range []int{-10000, 5} {
		q := config.Quality{Default: "p", Profiles: []core.QualityProfile{{Name: "p", CustomFormatScores: map[string]int{"repack": 5, core.FormatRepackProper: weight}}}}
		caps := appleTVCaps()
		profile := SelectProfile(q, caps, nil)
		rel := parseRelease("The.Matrix.1999.PROPER.1080p.BluRay.x264-NOGRP", 0)
		score, err := scoreReleaseWith(scorer, rel, profile, caps, matrixTitle(), releasepolicy.Result{}, formatFacts{})
		if err != nil {
			t.Fatal(err)
		}
		blocked := false
		for _, m := range score.matches {
			if core.FormatBlocksRelease(m.ID, m.Score) {
				blocked = true
			}
		}
		if blocked != (weight < 0) || weight > 0 && score.total != 5 {
			t.Errorf("built-in %d and imported +5: blocked %t, score %d, matches %v", weight, blocked, score.total, score.matches)
		}
	}
}
