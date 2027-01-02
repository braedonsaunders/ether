package debrid

import (
	"encoding/json"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// localizedEpisodeTarget builds the target through JSON so the test compiles
// against builds that predate the additive title-language fields.
func localizedEpisodeTarget(t *testing.T, languages, others []string) *core.ReleaseTarget {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"season": 1, "episode": 1, "showYear": 2022, "episodeTitle": "The Engram",
		"titleLanguages": languages, "otherEpisodeTitles": others,
	})
	if err != nil {
		t.Fatal(err)
	}
	var target core.ReleaseTarget
	if err := json.Unmarshal(raw, &target); err != nil {
		t.Fatal(err)
	}
	return &target
}

// A dubbed file may carry the episode title in its own language. #1187 made
// the release-name check accept that unless the subtitle names another
// episode; the open-time file check must reach the same verdict.
func TestFileIdentityAcceptsLocalizedEpisodeSubtitle(t *testing.T) {
	siblings := []string{"Encoding", "Consolidation", "Detachment", "Disruption", "Transience", "Extinction", "Reclamation"}
	target := func() *core.ReleaseTarget { return localizedEpisodeTarget(t, []string{"en"}, siblings) }
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"The.Terminal.List.S01E01.L.engramma.iTALiAN.MULTi.1080p.AMZN.WEB-DL.DDP5.1.H.264-MeM.GP.mkv", true},
		{"The.Terminal.List.1x01.L.Engramma.ITA.ENG.1080p.AMZN.WEBRip.AAC.x265-Pir8.mkv", true},
		{"The.Terminal.List.1x01.L.Engramma.ITA.ENG.1080p.AMZN.WEBRip.AAC.x265-Pir8/The.Terminal.List.1x01.L.Engramma.ITA.ENG.1080p.AMZN.WEBRip.AAC.x265-Pir8.mkv", true},
		// A dubbed file whose subtitle names another episode is still rejected.
		{"The.Terminal.List.S01E01.Encoding.iTALiAN.1080p.WEB-DL.mkv", false},
		{"The.Terminal.List.S01E01.Detachment.ITA.ENG.1080p.WEB-DL.mkv", false},
		// Other numbers are never rescued by a language tag.
		{"The.Terminal.List.S01E02.Codifica.iTALiAN.1080p.WEB-DL.mkv", false},
		// A file in the catalogue's own language keeps the strict check.
		{"The.Terminal.List.S01E01.Something.Else.ENG.1080p.WEB-DL.mkv", false},
		{"The.Terminal.List.S01E01.Something.Else.1080p.WEB-DL.mkv", false},
		// Unchanged: matching or missing subtitles.
		{"The.Terminal.List.S01E01.The.Engram.1080p.WEB-DL.mkv", true},
		{"The.Terminal.List.S01E01.1080p.WEB-DL.mkv", true},
	} {
		if got := fileIdentityMatches(File{Path: tc.path}, target()); got != tc.want {
			t.Errorf("fileIdentityMatches(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
	// A target built before this change carries no title languages and keeps
	// the strict check.
	legacy := localizedEpisodeTarget(t, nil, siblings)
	if fileIdentityMatches(File{Path: "The.Terminal.List.S01E01.L.engramma.iTALiAN.MULTi.1080p.AMZN.WEB-DL.DDP5.1.H.264-MeM.GP.mkv"}, legacy) {
		t.Error("target without title languages accepted a translated subtitle")
	}
	// A series whose original language is Italian names its episodes in
	// Italian already: an Italian file with another subtitle stays rejected.
	italian := localizedEpisodeTarget(t, []string{"en", "it"}, siblings)
	if fileIdentityMatches(File{Path: "The.Terminal.List.S01E01.L.engramma.iTALiAN.MULTi.1080p.AMZN.WEB-DL.DDP5.1.H.264-MeM.GP.mkv"}, italian) {
		t.Error("file in a known title language accepted with a different subtitle")
	}
}

// The fields are stored with the target; a resumed play reads them back from
// JSON and must still accept the dubbed file.
func TestDubbedFileAcceptedAfterTargetJSONRoundTrip(t *testing.T) {
	target := localizedEpisodeTarget(t, []string{"en"}, []string{"Encoding", "Consolidation"})
	raw, err := json.Marshal(target)
	if err != nil {
		t.Fatal(err)
	}
	var resumed core.ReleaseTarget
	if err := json.Unmarshal(raw, &resumed); err != nil {
		t.Fatal(err)
	}
	if len(resumed.TitleLanguages) != 1 || len(resumed.OtherEpisodeTitles) != 2 {
		t.Fatalf("title lists lost in round trip: %+v", resumed)
	}
	const path = "The.Terminal.List.S01E01.L.engramma.iTALiAN.MULTi.1080p.AMZN.WEB-DL.DDP5.1.H.264-MeM.GP.mkv"
	if !fileIdentityMatches(File{Path: path}, &resumed) {
		t.Error("dubbed file refused after the target was read back from storage")
	}
}

// A language pair such as SPA-ENG and a DUAL-AUDIO tag are release metadata,
// not an episode subtitle.
func TestFileIdentityLanguagePairIsNotEpisodeSubtitle(t *testing.T) {
	target := &core.ReleaseTarget{Season: 1, Episode: 1, ShowYear: 2024, EpisodeTitle: "The Hidden Hand"}
	for _, p := range []string{
		"Dune.Prophecy.S01E01.DUAL-AUDiO.SPA-ENG.1080p.WEB-DL.DDP5.1.Atmos.H.264.mkv",
		"Dune.Prophecy.S01E01.SPA-ENG.1080p.WEB-DL.mkv",
		"Dune.Prophecy.S01E01.ITA-ENG.1080p.WEB-DL.mkv",
		"Dune.Prophecy.S01E01.DUAL-AUDiO.1080p.WEB-DL.mkv",
	} {
		if !fileIdentityMatches(File{Path: p}, target) {
			t.Errorf("language tags read as a different episode title: %q", p)
		}
	}
	if fileIdentityMatches(File{Path: "Dune.Prophecy.S01E01.Two.Wolves.SPA-ENG.1080p.WEB-DL.mkv"}, target) {
		t.Error("a different subtitle before a language pair was accepted")
	}
}
