package resolver

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// The number of the season that is looked for can stand behind the title of a release that
// says no season, only an episode or a date.
func TestSeasonBehindTitle(t *testing.T) {
	const tour = "World Tin Tour"
	number, date := core.ReleaseInfo{Episodes: []int{1}}, core.ReleaseInfo{AirDate: "2026-10-17"}
	for _, tc := range []struct {
		title, show string
		season      int
		info        core.ReleaseInfo
		want        string
	}{
		{"World Tin Tour 4", tour, 4, number, ""},
		{"World Tin Tour 4", tour, 4, date, ""},
		{"World Tin Tour 14", tour, 14, number, ""},
		{"World Tin Tour-4", tour, 4, number, ""},
		{"World Tin Tour - 4", tour, 4, number, ""},
		{"Мой Дом4", "Мой Дом", 4, number, ""},
		{"Mon Été4", "Mon Été", 4, number, ""},
		{"세계 여행4", "세계 여행", 4, number, ""},
		{"World Tin Tour4", tour, 4, number, "title mismatch"},
		{"World Tin Tour 4", tour, 3, number, "title mismatch"},
		{"World Tin Tour 14", tour, 4, number, "title mismatch"},
		{"World Tin Tour 04", tour, 4, number, "title mismatch"},
		{"World Tin Tour 1", tour, 1, number, "title mismatch"},
		{"Мой Дом1", "Мой Дом", 1, number, "title mismatch"},
		{"Мой Дом4", "Мой Дом", 3, number, "title mismatch"},
		{"World Paper Tour 4", tour, 4, number, "title mismatch"},
		{"World Tin Tour 4", tour, 4, core.ReleaseInfo{Seasons: []int{4}, Episodes: []int{1}}, "title mismatch"},
		{"World Tin Tour 4", tour, 4, core.ReleaseInfo{}, "title mismatch"},
		{"4", "", 4, number, "title mismatch"},
	} {
		tc.info.Title = tc.title
		rel := core.Release{Name: tc.title + " E01 Night Out", Info: tc.info, Protocol: core.ProtocolTorrent}
		req := core.SearchRequest{Type: core.TypeEpisode, Title: tc.show, Season: tc.season, Episode: 1, EpisodeTitle: "Night Out", Released: time.Date(2026, 10, 17, 0, 0, 0, 0, time.UTC)}
		got := checkIdentityMetadata(rel, &core.Title{Type: core.TypeEpisode, ShowTitle: tc.show, Season: tc.season, Episode: 1}, req, "en-US", nil, false, nil, nil, nil)
		if len(got) > len("title mismatch") && tc.want != "" {
			got = got[:len("title mismatch")]
		}
		if got != tc.want {
			t.Errorf("%q for season %d of %q, %+v: %q, want %q", tc.title, tc.season, tc.show, tc.info, got, tc.want)
		}
		if tc.season > 0 {
			any, ok := releaseparse.StripTrailingSeason(tc.title, 0)
			if one, is := releaseparse.StripTrailingSeason(tc.title, tc.season); is && (!ok || any != one) {
				t.Errorf("%q: %q for any season, %q for %d", tc.title, any, one, tc.season)
			}
		}
	}
}
