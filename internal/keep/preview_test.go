package keep

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// What a policy would keep: episodes that are out, those to come, those left
// out, and what the catalogue has not stored, which is never told as nothing.
func TestPreviewOf(t *testing.T) {
	now := day(15)
	ep := func(season, episode int, at time.Time) core.ListedEpisode {
		return core.ListedEpisode{Key: core.EpisodeKey(9, season, episode), Season: season, Episode: episode, AirDate: at}
	}
	// Season 1 is whole, season 2 has one of its three, season 3 was never
	// loaded, of season 4 not even the count is known.
	list := core.EpisodeList{Listed: true,
		Seasons: []core.ListedSeason{{Season: 0, Count: 4}, {Season: 1, Count: 2, Whole: true}, {Season: 2, Count: 3}, {Season: 3, Count: 8}, {Season: 4}, {Season: 5, Count: 3, Whole: true}},
		Episodes: []core.ListedEpisode{ep(0, 1, day(1)), ep(1, 1, day(1)), ep(1, 2, day(2)), ep(2, 1, day(3)),
			ep(5, 1, day(14)), ep(5, 2, day(21)), ep(5, 3, time.Time{})},
	}
	unlisted := list
	unlisted.Listed = false
	full := core.EpisodeList{Listed: true, Seasons: []core.ListedSeason{{Season: 1, Count: 1, Whole: true}}, Episodes: []core.ListedEpisode{ep(1, 1, day(1))}}
	short := full
	short.Listed = false
	// Season 2 was only announced, season 0 has no known count.
	empty := core.EpisodeList{Listed: true, Seasons: []core.ListedSeason{{Season: 0}, {Season: 1, Count: 1, Whole: true}, {Season: 2}},
		Episodes: []core.ListedEpisode{ep(0, 1, day(1)), ep(1, 1, day(1))}}
	kept := map[core.RatingKey]int64{core.EpisodeKey(9, 1, 2): 7}
	for _, tc := range []struct {
		name     string
		list     core.EpisodeList
		p        Policy
		want     PreviewCounts
		complete bool
		next     core.RatingKey
		seasons  int
	}{
		{"all seasons", list, Policy{All: true, Future: true, Since: now}, PreviewCounts{4, 2, 4, 10, 1}, false, core.EpisodeKey(9, 5, 2), 6},
		{"with specials", list, Policy{All: true, Specials: true}, PreviewCounts{5, 2, 0, 13, 1}, false, core.EpisodeKey(9, 5, 2), 6},
		{"a whole season", list, Policy{Seasons: []int{1}}, PreviewCounts{2, 0, 18, 0, 1}, true, 0, 6},
		// All that is missing is older than season 5, which has begun.
		{"only new", list, Policy{Future: true, Since: now}, PreviewCounts{0, 2, 18, 0, 1}, true, core.EpisodeKey(9, 5, 2), 6},
		{"only new, since before", list, Policy{Future: true, Since: day(4)}, PreviewCounts{1, 2, 7, 10, 1}, false, core.EpisodeKey(9, 5, 2), 6},
		{"a season without a count", list, Policy{Seasons: []int{4}}, PreviewCounts{0, 0, 20, 0, 1}, false, 0, 6},
		{"a season nobody knows", list, Policy{Seasons: []int{1, 8}}, PreviewCounts{2, 0, 18, 0, 1}, false, 0, 7},
		// A season that is not in the list counts only if the policy would keep it.
		{"a whole season, another is not listed", unlisted, Policy{Seasons: []int{1}}, PreviewCounts{2, 0, 18, 0, 1}, true, 0, 6},
		{"nothing, a season is not listed", unlisted, Policy{}, PreviewCounts{0, 0, 20, 0, 1}, true, 0, 6},
		{"all, everything stored but a season not listed", short, Policy{All: true}, PreviewCounts{1, 0, 0, 0, 0}, false, 0, 1},
		{"all, everything stored and listed", full, Policy{All: true}, PreviewCounts{1, 0, 0, 0, 0}, true, 0, 1},
		{"only new, a season is not listed", short, Policy{Future: true, Since: now}, PreviewCounts{0, 0, 1, 0, 0}, false, 0, 1},
		{"a season and new ones, a season is not listed", short, Policy{Seasons: []int{1}, Future: true, Since: now}, PreviewCounts{1, 0, 0, 0, 0}, false, 0, 1},
		{"the season that is not listed", short, Policy{Seasons: []int{1, 2}}, PreviewCounts{1, 0, 0, 0, 0}, false, 0, 2},
		{"specials, which a list not loaded may lack", short, Policy{Seasons: []int{1}, Specials: true}, PreviewCounts{1, 0, 0, 0, 0}, false, 0, 1},
		{"specials, which the show does not have", full, Policy{Seasons: []int{1}, Specials: true}, PreviewCounts{1, 0, 0, 0, 0}, true, 0, 1},
		{"a season without episodes", empty, Policy{All: true}, PreviewCounts{1, 0, 1, 0, 0}, false, 0, 3},
		{"beside a season without episodes", empty, Policy{Seasons: []int{1}}, PreviewCounts{1, 0, 1, 0, 0}, true, 0, 3},
		{"specials without a count", empty, Policy{Seasons: []int{1}, Specials: true}, PreviewCounts{2, 0, 0, 0, 0}, false, 0, 3},
		{"a show nothing is stored of", core.EpisodeList{}, Policy{All: true}, PreviewCounts{}, false, 0, 0},
	} {
		got := previewOf(tc.list, tc.p, now, kept, func(core.RatingKey) *bool { return nil })
		var next core.RatingKey
		if got.Next != nil {
			next = got.Next.Key
		}
		if got.PreviewCounts != tc.want || got.Complete != tc.complete || next != tc.next || len(got.Seasons) != tc.seasons {
			t.Errorf("%s: %+v complete %v next %v, %d seasons; want %+v", tc.name, got.PreviewCounts, got.Complete, next, len(got.Seasons), tc)
		}
		var sum PreviewCounts
		for _, s := range got.Seasons {
			if n := s.Included + s.Upcoming + s.LeftOut + s.Unknown; n != s.Episodes {
				t.Errorf("%s: season %d tells of %d of %d episodes", tc.name, s.Season, n, s.Episodes)
			}
			sum.add(s.PreviewCounts)
		}
		if sum != got.PreviewCounts {
			t.Errorf("%s: the seasons add up to %+v", tc.name, sum)
		}
	}
}
