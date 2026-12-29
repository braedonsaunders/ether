package releaseparse

import (
	"slices"
	"testing"
)

// Seasons joined by "&", "+", "," or "and" are a list, two side by side are a range, and
// what only looks like that keeps its first season.
func TestParseSeasonLists(t *testing.T) {
	for _, tc := range []struct {
		name     string
		seasons  []int
		episodes []int // none for a pack
	}{
		{"Show.S01.&.S02.1080p.WEB-DL.H264-GRP", []int{1, 2}, nil},
		{"Show S01+S02 1080p WEB-DL", []int{1, 2}, nil},
		{"Show S01, S02 1080p WEB-DL", []int{1, 2}, nil},
		{"Show S01, S02 and S03 1080p WEB-DL", []int{1, 2, 3}, nil},
		{"Show S01, S02, & S03 1080p WEB-DL", []int{1, 2, 3}, nil},
		{"Show.S01.S02.S03.1080p.BluRay.x265-GRP", []int{1, 2, 3}, nil},
		{"Show.S01S02.1080p.BluRay.x265-GRP", []int{1, 2}, nil},
		{"Show.S01S02S03.1080p.BluRay.x265-GRP", []int{1, 2, 3}, nil},
		{"Show S01 & S03 1080p WEB-DL", []int{1, 3}, nil},
		{"Show S1, S6 1080p WEB-DL", []int{1, 6}, nil},
		{"Show (2009) S01 S06 (1080p BluRay x265)", []int{1, 2, 3, 4, 5, 6}, nil},
		{"Show.S01S06.1080p.BluRay.x265-GRP", []int{1, 2, 3, 4, 5, 6}, nil},
		{"Show S01 S06 & S08 1080p", []int{1, 2, 3, 4, 5, 6, 8}, nil},
		{"Show S01 S02 S04 1080p", []int{1, 2, 4}, nil},
		{"Show S01 & 02 1080p WEB-DL", []int{1, 2}, nil},
		{"Show S01 & S02 Extras", []int{1, 2}, nil},
		{"Show [S01 & S02] [1080p]", []int{1, 2}, nil},
		{"Show S00 + S01 1080p", []int{0, 1}, nil},
		{"Show S2023 & S2024 1080p", []int{2023, 2024}, nil},
		{"Show Season 1 and 2", []int{1, 2}, nil},
		{"Show Season 1 and 2 Complete", []int{1, 2}, nil},
		{"Show Season 1 and 2 (2024)", []int{1, 2}, nil},
		{"Show Season 1 and 2 2024 1080p WEB-DL", []int{1, 2}, nil},
		{"Show (Season 1 and 2) by Somebody", []int{1, 2}, nil},
		{"Show.Seasons.1.and.2.1080p.WEB-DL.H264-GRP", []int{1, 2}, nil},
		{"[Group] Show [Season 1+2+OVA] [1080p]", []int{1, 2}, nil},
		{"[Group] Show S01+02+OVA [1080p]", []int{1, 2}, nil},
		{"Show Season 1 and 2 + Extras 1080p", []int{1, 2}, nil},
		{"Show Seasons 1, 2 & 3 1080p", []int{1, 2, 3}, nil},
		{"Show.Season.1.and.2.AMZN.WEB-DL.1080p", []int{1, 2}, nil},
		{"Show.Season.1.and.2.10bit.x265.1080p", []int{1, 2}, nil},
		{"Show.Season.1.and.2.DV.HDR.2160p", []int{1, 2}, nil},
		{"Show.Season.1.and.2.HDR10+.2160p", []int{1, 2}, nil},
		{"Show Season 1 and 2 Dual Audio 1080p", []int{1, 2}, nil},
		{"Show Seasons 1, 2 & Movies 1080p", []int{1, 2}, nil},
		{"Show Season 1 & Season 2 OVAs", []int{1, 2}, nil},
		{"Show 1st Season & 2nd Season", []int{1, 2}, nil},
		{"Show S01-S03 & S05 1080p", []int{1, 2, 3, 5}, nil},
		{"Show S01 & S03-S05 1080p", []int{1, 3, 4, 5}, nil},
		{"Show Seasons 1-3 & 5 1080p", []int{1, 2, 3, 5}, nil},

		{"Show S02 - 05 (1080p)", []int{2}, []int{5}},
		{"Show Season 2 - 05 (1080p)", []int{2}, []int{5}},
		{"Show S01 & S02E05 1080p", []int{2}, []int{5}},
		{"Show S01 & S02 - 05 (1080p)", []int{2}, []int{5}},
		{"Show S01E01 & S01E02 1080p", []int{1}, []int{1, 2}},
		{"The Four Seasons 1981 1080p BluRay", nil, nil},
		{"Show Season 1 and 2160p", []int{1}, nil},
		{"Show S01 & 1080p", []int{1}, nil},
		{"Show S01 & 5.1 AAC", []int{1}, nil},
		{"Show S01, 10bit x265", []int{1}, nil},
		{"Show S01, 10 bit x265", []int{1}, nil},
		{"Show Season 1 and 2024 Special", []int{1}, nil},
		{"Show Season 1 and 2 2024 Special", []int{1}, nil},
		{"Show Season 1 and 2 Parts", []int{1}, nil},
		{"Show Season 1 and 2 OVAs", []int{1}, nil},
		{"Show Seasons 1, 2 & 3 OVAs", []int{1}, nil},
		{"Show Season 1, 2 Subs", []int{1}, nil},
		{"Show Season 1 and 2 - 05 1080p", []int{1}, nil},
		{"Show S01 + Extras", []int{1}, nil},
		{"Show S01 02 1080p", []int{1}, nil},
		{"Show Season 1 Season 2", []int{1}, nil},
		{"Show S02 & S01 1080p", []int{2}, nil},
		{"Show S01 & S99 1080p", []int{1}, nil},
		{"Show S01 S32 1080p", []int{1}, nil},
		{"Show Season 1 S01 1080p", []int{1}, nil},
		{"Show S01-S03 S05 1080p", []int{1, 2, 3}, nil},
		{"Show S02S01 1080p", nil, nil},
		{"Show S01 S02S01 1080p", []int{1}, nil},
		{"Show S01 S2S3XYZ 1080p", []int{1}, nil},
		{"Show S01 S02S03E01 1080p", []int{1}, nil},
		{"Show S01 & 02S03 1080p", []int{1}, nil},
		{"Show Season 1 and 2 (2024 Special)", []int{1}, nil},
		{"Show Season 1 and 2 (2 Parts)", []int{1}, nil},
		{"Show Season 1 and 2 [Group]", []int{1}, nil},
		{"Show Season 1, 2 (Subs)", []int{1}, nil},
		{"Show Season 1, 2 Eng Subs 1080p", []int{1}, nil},
		{"Show Season 1, 2 MultiSub 1080p", []int{1}, nil},
	} {
		got := Parse(tc.name)
		if !slices.Equal(got.Seasons, tc.seasons) || !slices.Equal(got.Episodes, tc.episodes) || got.FullSeason != (tc.episodes == nil && tc.seasons != nil) {
			t.Errorf("%q: seasons %v, episodes %v, whole %v; want %v, %v", tc.name, got.Seasons, got.Episodes, got.FullSeason, tc.seasons, tc.episodes)
		}
	}
}

// What stands around a list of seasons stays what it is, and no film becomes a pack.
func TestParseAroundSeasonLists(t *testing.T) {
	for _, tc := range []struct {
		name, title, group string
		year               int
		seasons            []int
	}{
		{"Show.S01S02.1080p.BluRay.x265-GRP", "Show", "GRP", 0, []int{1, 2}},
		{"Show.2019.S01.&.S02.1080p.WEB-DL-GRP", "Show", "GRP", 2019, []int{1, 2}},
		{"Show Season 1 and 2 (2024) 1080p", "Show", "", 2024, []int{1, 2}},
		{"Show [S01 & S02] 1080p", "Show", "", 0, []int{1, 2}},
		{"Show 1080p [S01S02]", "Show", "", 0, []int{1, 2}},
		{"Show 1080p [...]", "Show", "", 0, nil},
		{"[S02S01] Show 2024 1080p", "Show", "S02S01", 2024, nil},
		{"The.Film.2024.1080p.WEB-DL-S01S02", "The Film", "S01S02", 2024, nil},
		{"www.s01s02.com - Film.2024.1080p.WEB-DL", "www s01s02 com - Film", "", 2024, nil},
		{"The.Complete.S02S01.2020.1080p", "The Complete S02S01", "", 2020, nil},
	} {
		got := Parse(tc.name)
		if got.Title != tc.title || got.Group != tc.group || got.Year != tc.year || !slices.Equal(got.Seasons, tc.seasons) || got.FullSeason != (tc.seasons != nil) {
			t.Errorf("%q: %q by %q of %d, seasons %v, whole %v", tc.name, got.Title, got.Group, got.Year, got.Seasons, got.FullSeason)
		}
	}
	for name, want := range map[string]seriesYear{
		"Show.2019.S01S02.2020.1080p": {year: 2019, cut: true},
		"Show.S02S01.2020.1080p":      {},
	} {
		if got := episodeSeriesYear(name); got != want {
			t.Errorf("%q: %+v, want %+v", name, got, want)
		}
	}
}
