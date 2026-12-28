package releaseparse

import "testing"

// A mark behind the number is no episode title: the only file of a real copy was
// refused for it.
func TestAMarkBehindTheNumberIsNoEpisodeTitle(t *testing.T) {
	for _, mark := range []string{"FLEMISH", "DUTCH", "HLG", "HDR", "HDR10", "DV", "SDR", "SUBFRENCH", "TRUEFRENCH", "FRENCH", "VOSTFR", "VFF", "VFQ", "BASQUE", "WELSH",
		"CATALAN", "GALICIAN", "GERMAN", "GERMAN.DL", "GERMAN.DUBBED", "MULTI", "NORDiC", "SWEDISH", "DANiSH", "NORWEGiAN", "FiNNiSH", "iTALiAN", "SPANiSH", "PORTUGUESE", "POLiSH",
		"CZECH", "HUNGARiAN", "GREEK", "TURKiSH", "RUSSiAN", "KOREAN", "JAPANESE", "CHiNESE", "HiNDi", "ARABiC", "HEBREW", "SUBBED", "DUAL", "REPACK", "PROPER", "iNTERNAL", "50FPS", "IRISH"} {
		name := "Spoon.Parade.S03E02." + mark + ".1080p.WEB.h264-QUAY.mkv"
		if !EpisodeTitleMatches(name, "The Long Table") {
			t.Errorf("%s is read as another episode's title", mark)
		}
	}
	if EpisodeTitleMatches("Spoon.Parade.S03E02.The.Short.Chair.1080p.WEB.h264-QUAY.mkv", "The Long Table") {
		t.Error("another title is accepted")
	}
	if !EpisodeTitleEvidence("Spoon.Parade.S00E02.My.Welsh.Cousin.1080p.WEB.h264-QUAY.mkv", "My Welsh Cousin") {
		t.Error("a mark in the middle of a title cuts it")
	}
	if !EpisodeTitleMatches("Spoon.Parade.S03E02.The.Long.Table.FLEMISH.1080p.WEB.h264-QUAY.mkv", "The Long Table") {
		t.Error("the title before a mark isn't read")
	}
}
