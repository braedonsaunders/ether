package episodeorder

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// Bounds on the alternate orders read for one series, and the shortest pause
// in broadcasting that can separate two parts. A division without such a pause
// need not be the one releases number by.
const (
	maxSplitSeasons = 40
	maxSplitGroups  = 6
	minSplitBreak   = 28 * 24 * time.Hour
)

var reSplitSeasonName = regexp.MustCompile(`(?i)^\s*(?:season|staffel|saison|stagione|temporada)\s*0*(\d{1,2})\b`)

// SeasonSplit reports the later season releases use for an episode of a series
// TMDB lists as a single season. It answers only when a TMDB episode group
// divides exactly the catalogue's episodes into consecutive named seasons, each
// after a pause in broadcasting, and every such group puts the episode in the
// same part. Anything less certain reports no split. It leaves the owner's
// release preference to the caller.
func (s *Service) SeasonSplit(ctx context.Context, show core.RatingKey, season, episode int, layout core.EpisodeLayout) (core.SeasonSplit, bool, error) {
	var none core.SeasonSplit
	count := soleSeasonEpisodes(layout)
	if season != 1 || episode <= 1 || episode > count || show.Allocated() || !s.groupsConfigured() {
		return none, false, nil
	}
	summaries, err := s.groups(ctx, show)
	if err != nil {
		return none, false, err
	}
	var found core.SeasonSplit
	read := 0
	for _, summary := range summaries {
		if summary.GroupCount < 2 || summary.GroupCount > maxSplitSeasons || summary.EpisodeCount < count {
			continue
		}
		if read == maxSplitGroups {
			break
		}
		read++
		g, err := s.group(ctx, summary.ID)
		if err != nil {
			return none, false, err
		}
		part, ok := splitPart(g, episode, count)
		if !ok {
			continue
		}
		if found.Season != 0 && (part.Season != found.Season || part.Offset != found.Offset || part.Length != found.Length) {
			return none, false, nil
		}
		found = part
	}
	// The first part is numbered like the catalogue season.
	if found.Season < 2 {
		return none, false, nil
	}
	return found, true, nil
}

// soleSeasonEpisodes is the episode count of a series that has exactly one
// fully mirrored season numbered from 1 without gaps, else 0.
func soleSeasonEpisodes(layout core.EpisodeLayout) int {
	if len(layout.Seasons) != 1 || !layout.Seasons[1] || !layout.Complete[1] {
		return 0
	}
	count := 0
	for {
		if _, ok := layout.Numbers[core.EpisodeNumber{Season: 1, Episode: count + 1}]; !ok {
			break
		}
		count++
	}
	if count != len(layout.Numbers) {
		return 0
	}
	return count
}

// splitPart reads a group as a division of season 1 (episodes 1..count) into
// seasons 1..n, each named for its number and aired after a break, and returns
// the part holding episode. Specials subgroups are ignored.
func splitPart(g *tmdb.EpisodeGroup, episode, count int) (core.SeasonSplit, bool) {
	var part core.SeasonSplit
	offset := tmdb.GroupSeasonOffset(g)
	seasons := map[int][]tmdb.OrderedEpisode{}
	for _, sub := range g.Groups {
		if !slices.ContainsFunc(sub.Episodes, func(e tmdb.OrderedEpisode) bool { return e.SeasonNumber != 0 }) {
			continue
		}
		number := sub.Order + offset
		named := reSplitSeasonName.FindStringSubmatch(sub.Name)
		if named == nil || named[1] != strconv.Itoa(number) || seasons[number] != nil {
			return part, false
		}
		seasons[number] = sub.Episodes
	}
	if len(seasons) < 2 {
		return part, false
	}
	next := 1
	var aired time.Time
	titles := map[int]string{}
	for number := 1; number <= len(seasons); number++ {
		episodes := slices.Clone(seasons[number])
		if len(episodes) == 0 {
			return part, false
		}
		slices.SortStableFunc(episodes, func(a, b tmdb.OrderedEpisode) int { return a.Order - b.Order })
		first := next
		if number > 1 {
			resumed, err := time.Parse(time.DateOnly, episodes[0].AirDate)
			if err != nil || aired.IsZero() || resumed.Sub(aired) < minSplitBreak {
				return part, false
			}
		}
		for _, e := range episodes {
			if e.SeasonNumber != 1 || e.EpisodeNumber != next {
				return part, false
			}
			titles[next] = e.Name
			next++
		}
		aired, _ = time.Parse(time.DateOnly, episodes[len(episodes)-1].AirDate)
		if episode >= first && episode < next {
			part = core.SeasonSplit{Season: number, Offset: first - 1, Length: next - first}
		}
	}
	if next-1 != count || part.Season == 0 {
		return core.SeasonSplit{}, false
	}
	part.Titles = titles
	return part, true
}
