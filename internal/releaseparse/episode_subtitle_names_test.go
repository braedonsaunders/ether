package releaseparse

import "testing"

func TestEpisodeTitleMatchesIgnoresLanguagePairs(t *testing.T) {
	for _, name := range []string{
		"Dune.Prophecy.S01E01.DUAL-AUDiO.SPA-ENG.1080p.WEB-DL.DDP5.1.Atmos.H.264",
		"Dune.Prophecy.S01E01.SPA-ENG.1080p.WEB-DL",
		"Dune.Prophecy.S01E01.ENG-ITA.1080p.WEB-DL",
		"Dune.Prophecy.S01E01.DUAL-AUDiO.1080p.WEB-DL",
	} {
		if !EpisodeTitleMatches(name, "The Hidden Hand") {
			t.Errorf("EpisodeTitleMatches(%q) = false, want true", name)
		}
	}
	// A hyphenated title word is not a language pair.
	if EpisodeTitleMatches("Show.S01E01.Spa-Day.1080p.WEB-DL", "The Hidden Hand") {
		t.Error("hyphenated subtitle treated as a language pair")
	}
}
