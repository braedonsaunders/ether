package releasepolicy

import (
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// NumberedEpisode is one episode in one order of a series.
type NumberedEpisode struct {
	Key             core.RatingKey
	Season, Episode int
	Day             EpisodeDay
}

// EpisodeNumbers is everything stored about how the episodes of a series are counted.
// Specials have no part in it.
type EpisodeNumbers struct {
	// Episodes are in the order that Ether shows.
	Episodes []NumberedEpisode
	// Splits are the later parts of the series' only season, which copies call seasons.
	Splits []core.SeasonSplit
	// Others are the orders of other sources, of the same episodes.
	Others [][]NumberedEpisode
	// Namesake tells that another series has one of its names.
	Namesake bool
}

const (
	// outLately is how long before a copy came its episode can have been out for the day
	// to say which one it is. A weekly series has only one such episode.
	outLately = 7 * 24 * time.Hour
	// outAheadOf is how long before its day a copy can belong to an episode by its number.
	outAheadOf = 30 * 24 * time.Hour
	// seasonBreak and seasonLeast are what a pause must be, and how many episodes come
	// before it, for copies to begin a new season after it.
	seasonBreak = 8 * 7 * 24 * time.Hour
	seasonLeast = 6
)

// SingleNumber reads the numbers of a copy of a single episode.
func SingleNumber(info core.ReleaseInfo) (season, episode int, ok bool) {
	if info.FullSeason || info.Cour > 0 || info.AirDate != "" || len(info.AbsoluteEpisodes) > 0 ||
		len(info.Seasons) != 1 || len(info.Episodes) != 1 || info.Seasons[0] < 1 || info.Episodes[0] < 1 {
		return 0, 0, false
	}
	return info.Seasons[0], info.Episodes[0], true
}

// Find says which episode a copy is that counts the seasons in another way than Ether:
// by the parts of a season, by the order of another source, and last by the only
// episode that has just been out. The first of them that gives exactly one episode
// decides, and a copy that fits none belongs to none. A number that the series has
// itself is that episode's and never asked for here.
func (n EpisodeNumbers) Find(r core.Release) (NumberedEpisode, bool) {
	season, episode, ok := SingleNumber(r.Info)
	if !ok {
		return NumberedEpisode{}, false
	}
	for _, ep := range n.Episodes {
		if ep.Season == season && ep.Episode == episode {
			return NumberedEpisode{}, false
		}
	}
	posted := PostedAt(r)
	for _, split := range n.Splits {
		if split.Season == season && !split.RequireTitle {
			return n.inPart(r, split, episode, posted)
		}
	}
	var found NumberedEpisode
	listed := false
	for _, order := range n.Others {
		for _, ep := range order {
			listed = listed || ep.Season == season
			if ep.Season != season || ep.Episode != episode {
				continue
			}
			own, known := n.byKey(ep.Key)
			if !known || found.Key != 0 && found.Key != own.Key {
				return NumberedEpisode{}, false
			}
			found = own
		}
	}
	if found.Key != 0 {
		return found, true
	}
	if listed {
		return NumberedEpisode{}, false // the source will know the number soon
	}
	return n.justOut(season, episode, posted)
}

func (n EpisodeNumbers) byKey(key core.RatingKey) (NumberedEpisode, bool) {
	for _, ep := range n.Episodes {
		if ep.Key == key {
			return ep, true
		}
	}
	return NumberedEpisode{}, false
}

// inPart reads a number in a later part of the only season. Some copies begin again at
// one, others count on. Where both are possible the title in the name decides, and then
// the day.
func (n EpisodeNumbers) inPart(r core.Release, split core.SeasonSplit, episode int, posted time.Time) (NumberedEpisode, bool) {
	var fits []NumberedEpisode
	add := func(number int) {
		if number <= split.Offset || number > split.Offset+split.Length {
			return
		}
		for _, ep := range n.Episodes {
			if ep.Season == 1 && ep.Episode == number {
				fits = append(fits, ep)
			}
		}
	}
	add(split.Offset + episode)
	add(episode)
	titled := 0
	for number, title := range split.Titles {
		if releaseparse.EpisodeTitleEvidence(r.Name, title) {
			if titled != 0 {
				titled = -1
				break
			}
			titled = number
		}
	}
	if titled > 0 {
		for _, ep := range fits {
			if ep.Episode == titled {
				return ep, true
			}
		}
		return NumberedEpisode{}, false
	}
	if len(fits) == 1 {
		return fits[0], true
	}
	var near []NumberedEpisode
	for _, ep := range fits {
		if !posted.IsZero() && !ep.Day.Start.IsZero() && ep.Day.Start.After(posted.Add(-outLately)) && ep.Day.Start.Before(posted.Add(outAheadOf)) {
			near = append(near, ep)
		}
	}
	if len(near) == 1 {
		return near[0], true
	}
	return NumberedEpisode{}, false
}

// justOut takes the only episode whose day began in the week before the copy came, when
// the copy's season is one that nobody lists and its number is this episode's, in
// its season or since the last long pause of the only season.
func (n EpisodeNumbers) justOut(season, episode int, posted time.Time) (NumberedEpisode, bool) {
	if posted.IsZero() || n.Namesake {
		return NumberedEpisode{}, false
	}
	var out NumberedEpisode
	last, number := 0, 0 // the parts the pauses make, and where the episode is in its
	part, count, whole := 1, 0, true
	var before time.Time
	for _, ep := range n.Episodes {
		if ep.Season >= season {
			return NumberedEpisode{}, false
		}
		whole = whole && ep.Season == 1
		if start := ep.Day.Start; !start.IsZero() {
			if !before.IsZero() && start.Sub(before) >= seasonBreak {
				whole = whole && count >= seasonLeast
				part, count = part+1, 0
			}
			before = start
			if start.After(posted.Add(-outLately)) && !start.After(posted) {
				if out.Key != 0 {
					return NumberedEpisode{}, false
				}
				out, last, number = ep, part, count+1
			}
		}
		count++
	}
	if out.Key == 0 || out.Episode != episode && !(whole && last == season && number == episode) {
		return NumberedEpisode{}, false
	}
	return out, true
}
