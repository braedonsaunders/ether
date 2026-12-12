package releaseparse

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestEpisodeTitleIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		ok         bool
	}{
		{"Space.Pilot.S02E02.Light.1080p.WEB.H264-GRP", "Stone and Sky", false},
		{"Example.Show.S01E01.Q.R.S.T.1080p.WEB-DL", "Q.R.S.T.", true},
		{"Example.Show.S01E01.Q.R.S.T.1080p.WEB-DL", "A Different Episode", false},
		{"Space.Pilot.S02E02.Stone.and.Sky.1080p.WEB.H264-GRP", "Stone & Sky", true},
		{"Space.Pilot.S02E02.1080p.WEB.H264-GRP", "Stone and Sky", true},
		{"Space.Pilot.S02E02.REPACK.1080p.WEB.H264-GRP", "Stone and Sky", true},
		{"Space.Pilot.S02E02.ENG.1080p.WEB.H264-GRP", "Stone and Sky", true},
		{"Space.Pilot.S02E02.Light.1080p.WEB.H264-GRP", "Episode 2", true},
		{"Space.Pilot.S02E02.Stone.and.Sky.Part.2.720p.WEB.H264-GRP", "Stone and Sky (2)", true},
		{"Space.Pilot.S02E02.Stone.and.Sky.Pt02.720p.WEB.H264-GRP", "Stone and Sky (2)", true},
		{"Space.Pilot.S02E02.Stone.and.Sky.2.720p.WEB.H264-GRP", "Stone and Sky Part 2", true},
		{"Space.Pilot.S02E02.Stone.and.Sky.Part.1.720p.WEB.H264-GRP", "Stone and Sky (2)", false},
		{"Space.Pilot.S02E02.A.Part.of.Me.720p.WEB.H264-GRP", "A Part of Me", true},
	} {
		if got := EpisodeTitleMatches(tc.name, tc.want); got != tc.ok {
			t.Errorf("%q vs %q: %v", tc.name, tc.want, got)
		}
	}
	if got := EpisodeSeriesYear("Space.Pilot.2005.S02E02.2006.1080p", 2005); got != 2005 {
		t.Fatalf("series year %d", got)
	}
	if got := EpisodeSeriesYear("Space.Pilot.S02E02.2006.1080p", 2006); got != 0 {
		t.Fatalf("episode title became series year: %d", got)
	}
}

func TestEpisodeSubtitleConflictCatalogueTitles(t *testing.T) {
	const name = "Example.Show.S01E02.The.13th.Earl.1080p.WEB"
	title := &core.Title{Key: 2, Title: "Death on the Aether (2)"}
	for _, sibling := range []string{
		"The 13th Earl (1)", "The 13th Earl (2)", "The 13th Earl Part 1", "The 13th Earl Pt. 2",
		"The 13th Earl / Beauty Costs", "Beauty Costs + The 13th Earl", "Beauty Costs; The 13th Earl (1)",
	} {
		if !EpisodeSubtitleConflict(name, title, func() map[core.RatingKey][]string {
			return map[core.RatingKey][]string{3: {sibling}}
		}) {
			t.Errorf("subtitle did not identify sibling %q", sibling)
		}
	}
}

func TestEpisodeSubtitleReleaseTags(t *testing.T) {
	for _, tag := range []string{"BW", "FiNAL", "REPACK2", "REPACK3", "PROPER2"} {
		name := "Example.Show.S01E02.Order." + tag + ".1080p.WEB"
		if _, subtitle, ok := EpisodeNameParts(name); !ok || subtitle != "Order" {
			t.Errorf("%q: subtitle = %q, parsed = %t", name, subtitle, ok)
		}
	}
}

// Titles that separate words with "×" ("A × Brutal × Battlefield") reach
// release names as a standalone "x" ("A.x.Brutal.x.Battlefield").
func TestEpisodeTitleCrossSeparator(t *testing.T) {
	const name = "Hunter.X.Hunter.S01E51.A.x.Brutal.x.Battlefield.AAC2.0.1080p.Bluray.x265-SiQ"
	if !EpisodeTitleEvidence(name, "A × Brutal × Battlefield") {
		t.Errorf("EpisodeTitleEvidence(%q) missed its own × title", name)
	}
	if !EpisodeTitleMatches(name, "A × Brutal × Battlefield") {
		t.Errorf("EpisodeTitleMatches(%q) rejected its own × title", name)
	}
	for _, audio := range []string{"AAC2.0", "DTS5.1", "Opus2.0", "FLAC2.0"} {
		n := "Space.Pilot.S02E02.Stone.and.Sky." + audio + ".1080p.WEB.H264-GRP"
		if !EpisodeTitleEvidence(n, "Stone and Sky") {
			t.Errorf("EpisodeTitleEvidence(%q) read the audio layout as part of the title", n)
		}
	}
	if EpisodeTitleMatches(name, "Spider × Yorknew × Assemble") {
		t.Errorf("EpisodeTitleMatches(%q) accepted another × title", name)
	}
	for in, want := range map[string]string{
		"A × Brutal × Battlefield": "A Brutal Battlefield",
		"A x Brutal x Battlefield": "A Brutal Battlefield",
		"Spy×Family":               "Spy Family",
		"Malcolm X":                "Malcolm X",
		"X Marks the Spot":         "X Marks the Spot",
		"Stone and Sky":            "Stone and Sky",
	} {
		if got := DropTitleCrosses(in); got != want {
			t.Errorf("DropTitleCrosses(%q) = %q, want %q", in, got, want)
		}
	}
}
