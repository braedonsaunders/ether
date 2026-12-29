package releasepolicy

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// weekly are episodes that came once a week from each of the days on, all in one season.
func weekly(season int, parts ...any) []NumberedEpisode {
	var out []NumberedEpisode
	for i := 0; i < len(parts); i += 2 {
		from, _ := time.Parse(time.DateOnly, parts[i].(string))
		for n := range parts[i+1].(int) {
			start := from.AddDate(0, 0, 7*n)
			number := len(out) + 1
			out = append(out, NumberedEpisode{Key: core.EpisodeKey(1, season, number), Season: season, Episode: number, Day: EpisodeDay{Start: start, End: start.Add(24 * time.Hour)}})
		}
	}
	return out
}

func TestACopyThatCountsTheSeasonsInAnotherWay(t *testing.T) {
	parts := func(sizes ...int) []core.SeasonSplit {
		var out []core.SeasonSplit
		offset := 0
		for i, size := range sizes {
			if i > 0 {
				out = append(out, core.SeasonSplit{Season: i + 1, Offset: offset, Length: size, Titles: map[int]string{offset + 1: "The Lantern Returns"}})
			}
			offset += size
		}
		return out
	}
	one := func(name, posted string) core.Release {
		r := core.Release{Name: name, Info: releaseparse.Parse(name)}
		if posted != "" {
			at, err := time.Parse("2006-01-02 15:04", posted)
			if err != nil {
				t.Fatal(err)
			}
			r.PubDate = at
		}
		return r
	}
	three := EpisodeNumbers{Episodes: weekly(1, "2023-10-05", 24, "2025-07-10", 23, "2026-10-01", 12), Splits: parts(24, 23, 12)}
	longer := EpisodeNumbers{Episodes: weekly(1, "2026-01-01", 12, "2026-10-04", 13), Splits: parts(12, 13)}
	unknown := EpisodeNumbers{Episodes: weekly(1, "2026-01-01", 13, "2026-10-04", 12)}
	broadcaster := EpisodeNumbers{Episodes: append(weekly(17, "2025-10-05", 10), weekly(18, "2026-10-04", 12)...)}
	twice := broadcaster
	twice.Episodes = append(append([]NumberedEpisode{}, broadcaster.Episodes...), NumberedEpisode{Key: 99, Season: 18, Episode: 13, Day: EpisodeDay{Start: time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)}})
	shared := broadcaster
	shared.Namesake = true
	other := broadcaster
	other.Others = [][]NumberedEpisode{weekly(21, "2020-01-01", 12)}
	for i := range other.Others[0] {
		other.Others[0][i].Key = core.EpisodeKey(1, 18, i+1)
	}
	behind := other
	behind.Others = [][]NumberedEpisode{other.Others[0][:10]}
	for _, c := range []struct {
		why     string
		numbers EpisodeNumbers
		copy    core.Release
		episode int // zero: none
	}{
		{"begins again", three, one("Paper.Lantern.S02E11.1080p.WEB.H264-QUAY", ""), 35},
		{"the third part", three, one("Paper.Lantern.S03E12.1080p.WEB.H264-QUAY", ""), 59},
		{"counts on", three, one("Paper.Lantern.S02E26.1080p.WEB.H264-QUAY", ""), 26},
		{"counts on in the third part", three, one("Paper.Lantern.S03E49.1080p.WEB.H264-QUAY", ""), 49},
		{"a number of no episode", three, one("Paper.Lantern.S02E60.1080p.WEB.H264-QUAY", ""), 0},
		{"a part that isn't there", three, one("Paper.Lantern.S04E01.1080p.WEB.H264-QUAY", ""), 0},
		{"the series' own number", three, one("Paper.Lantern.S01E35.1080p.WEB.H264-QUAY", ""), 0},
		{"a pack", three, one("Paper.Lantern.S02.1080p.WEB.H264-QUAY", ""), 0},
		{"two episodes in one", three, one("Paper.Lantern.S02E11E12.1080p.WEB.H264-QUAY", ""), 0},

		{"either way, on the last day", longer, one("Paper.Lantern.S02E13.1080p.WEB.H264-QUAY", "2026-12-28 10:00"), 25},
		{"either way, on the first day", longer, one("Paper.Lantern.S02E13.1080p.WEB.H264-QUAY", "2026-10-04 10:00"), 13},
		{"either way, months later", longer, one("Paper.Lantern.S02E13.1080p.WEB.H264-QUAY", "2027-06-01 10:00"), 0},
		{"either way, without a time", longer, one("Paper.Lantern.S02E13.1080p.WEB.H264-QUAY", ""), 0},
		{"either way, with its title", longer, one("Paper.Lantern.S02E13.The.Lantern.Returns.1080p.WEB.H264-QUAY", ""), 13},
		{"the title of another episode", longer, one("Paper.Lantern.S02E05.The.Lantern.Returns.1080p.WEB.H264-QUAY", ""), 0},

		{"a pause and no known parts", unknown, one("Paper.Lantern.S02E02.1080p.WEB.H264-QUAY", "2026-10-11 09:00"), 15},
		{"the same, counting on", unknown, one("Paper.Lantern.S02E15.1080p.WEB.H264-QUAY", "2026-10-11 09:00"), 15},
		{"the same, the wrong part", unknown, one("Paper.Lantern.S03E02.1080p.WEB.H264-QUAY", "2026-10-11 09:00"), 0},
		{"the same, long after", unknown, one("Paper.Lantern.S02E02.1080p.WEB.H264-QUAY", "2026-10-25 09:00"), 0},

		{"the broadcaster counts more seasons", broadcaster, one("Harbour.Wives.S21E11.1080p.WEB.H264-QUAY", "2026-12-13 08:00"), 11},
		{"the next one, a day late", broadcaster, one("Harbour.Wives.S21E12.1080p.WEB.H264-QUAY", "2026-12-21 08:00"), 12},
		{"the next one in the days before it", broadcaster, one("Harbour.Wives.S21E12.1080p.WEB.H264-QUAY", "2026-12-18 08:00"), 0},
		{"a new season that isn't listed", broadcaster, one("Harbour.Wives.S19E01.1080p.WEB.H264-QUAY", "2026-12-22 08:00"), 0},
		{"a season that is listed", broadcaster, one("Harbour.Wives.S17E11.1080p.WEB.H264-QUAY", "2026-12-14 08:00"), 0},
		{"two episodes in one week", twice, one("Harbour.Wives.S21E11.1080p.WEB.H264-QUAY", "2026-12-16 08:00"), 0},
		{"another series has the name", shared, one("Harbour.Wives.S21E11.1080p.WEB.H264-QUAY", "2026-12-13 08:00"), 0},
		{"nobody knows when it came", broadcaster, one("Harbour.Wives.S21E11.1080p.WEB.H264-QUAY", ""), 0},
		{"another source knows the season and not yet the number", behind, one("Harbour.Wives.S21E11.1080p.WEB.H264-QUAY", "2026-12-13 08:00"), 0},
		{"another source counts like it", other, one("Harbour.Wives.S21E11.1080p.WEB.H264-QUAY", ""), 11},
	} {
		got, ok := c.numbers.Find(c.copy)
		if ok != (c.episode != 0) || ok && got.Episode != c.episode {
			t.Errorf("%s: %s is episode %d (%v), want %d", c.why, c.copy.Name, got.Episode, ok, c.episode)
		}
	}
}
