package resolver

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestBaseAnimeTitleForms(t *testing.T) {
	checkAnimeForms(t, func(req core.SearchRequest, _ *core.Title, _ string) core.SearchRequest { return req })
}

func checkAnimeForms(t *testing.T, configure func(core.SearchRequest, *core.Title, string) core.SearchRequest) {
	t.Helper()
	for _, tc := range []struct {
		series, alias, release, file string
		season, episode, absolute    int
	}{
		{"JoJo's Bizarre Adventure", "", "JoJo.s.Bizarre.Adventure.S01E01", "", 1, 1, 1},
		{"SPY x FAMILY", "", "SPYxFAMILY.S01E01", "", 1, 1, 1},
		{"Eighty Six", "86", "86 S01E01", "", 1, 1, 1},
		{"Dungeon", "DanMachi", "DanMachi S01E01", "", 1, 1, 1},
		{"Attack on Titan", "L'Attaque des Titans", "L'Attaque des Titans S01E01", "", 1, 1, 1},
		{"Mushoku Tensei II", "", "Mushoku Tensei 2 S01E01", "", 1, 1, 1},
		{"Attack on Titan Part 2", "", "Attack on Titan Pt 2 S01E01", "", 1, 1, 1},
		{"Dan Da Dan", "", "DanDaDan.S01E01", "", 1, 1, 1},
		{"Steins;Gate", "", "SteinsGate.S01E01", "", 1, 1, 1},
		{"Dr. STONE", "Doctor Stone", "Doctor.Stone.S01E01", "", 1, 1, 1},
		{"Frieren: Beyond Journey's End", "Frieren", "Frieren S01E01", "", 1, 1, 1},
		{"Jujutsu Kaisen", "", "Магическая битва / Jujutsu Kaisen S01E01", "", 1, 1, 1},
		{"Frieren: Beyond Journey's End", "Frieren", "葬送のフリーレン / Frieren S01E01", "", 1, 1, 1},
		{"Show", "", "Show 2 E01", "", 2, 1, 1},
		{"Show", "Show 2", "Show 2 - 01", "", 2, 1, 1},
		{"One Piece", "", "[SubsPlease] One Piece - 767 (1080p)", "", 18, 767, 767},
		{"Show", "Wano Arc", "Wano Arc S02E01", "", 2, 1, 1},
		{"Mushoku Tensei", "", "Mushoku Tensei S02 Complete [1080p]", "Mushoku Tensei S01E01.mkv", 2, 1, 24},
		{"Mushoku Tensei", "Mushoku Tensei Isekai Ittara Honki Dasu", "[MTBB] Mushoku Tensei Isekai Ittara Honki Dasu - 12", "", 1, 12, 12},
	} {
		t.Run(tc.release, func(t *testing.T) {
			title := core.Title{Type: core.TypeEpisode, ShowTitle: tc.series, Keywords: []string{"anime"}, Season: tc.season, Episode: tc.episode, AbsoluteEpisode: tc.absolute}
			if tc.alias != "" {
				title.ShowAlternativeTitles = []string{tc.alias}
			}
			req := searchRequestFor(&title)
			r := withParsed(core.Release{Name: tc.release, FileName: tc.file, Protocol: core.ProtocolTorrent})
			mapped := configure(req, &title, tc.alias)
			base := rejectIdentity(r, &title, req, "en-US")
			got := rejectIdentity(r, &title, mapped, "en-US")
			if base != "" || got != base {
				t.Fatalf("base=%q mapped=%q parsed=%+v", base, got, r.Info)
			}
		})
	}
}
