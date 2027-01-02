package releaseparse

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestRussianSeriesYearConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name string
		want int
	}{
		{"Сериал / Сезон 2 / 1991-1992 / WEB", 1991},
		{"Сериал / Сезон 2 [1991-1992, США, WEB]", 1991},
		{"Сериал / Сезон 2 [1992, США, WEB]", 0},
		{"Сериал / 20 серий [1992, США, WEB]", 0},
		{"Сериал / Сезон 2 [1991 WEB]", 0},
		{"Сериал / Сезон 2 [Group 1991, WEB]", 0},
		{"Сериал / Сезон 2 [1080, 2160, WEB]", 0},
		{"Сериал / Сезон 2 [1991-1980, WEB]", 0},
		{"Сериал (1980) Сезон 2 [1991, США]", 1980},
		{"1917 / Сезон 2 [1991, США]", 1917},
		{"Series S02 [1991, US]", 0},
	} {
		r := core.Release{Name: tc.name, Info: Parse(tc.name)}
		if got := EpisodeSeriesYearFor(&r, 1991); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestRussianPackNumbers(t *testing.T) {
	for _, name := range []string{"Сезон: 1-3 / Серии: 0-91 из 91", "1-3 сезоны: 1-91 серии из 91"} {
		info := Parse("Сериал / " + name)
		a := info.AbsoluteEpisodes
		if !slices.Equal(info.Seasons, []int{1, 2, 3}) || len(info.Episodes) != 0 || !info.FullSeason || len(a) != 91 || a[0] != 1 || a[90] != 91 {
			t.Errorf("%s: seasons %v local %v absolute %v", name, info.Seasons, info.Episodes, a)
		}
	}
	if info := Parse("Сериал / 20 серий"); !info.FullSeason || len(info.Episodes) != 0 {
		t.Errorf("count treated as an episode: %+v", info)
	}
}

func TestRussianNumericShow(t *testing.T) {
	info := Parse("Шоу 24 Сезон: 2 Серия: 5")
	if info.Title != "Шоу 24" || !EpisodeMatches(info, 2, 5) {
		t.Fatalf("title %q seasons %v episodes %v", info.Title, info.Seasons, info.Episodes)
	}
}
