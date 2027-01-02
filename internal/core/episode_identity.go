package core

import (
	"maps"
	"slices"
)

// MaxTargetEpisodeTitles bounds the sibling episode-title names carried on a
// release target.
const MaxTargetEpisodeTitles = 512

// OtherEpisodeTitles lists stored names of the series' other episodes,
// without names shared with the wanted episode (its title and its own stored
// aliases), for open-time file checks. Nil when the catalogue has no stored
// titles or the list cannot fit the bound, so the strict check stays.
func OtherEpisodeTitles(f EpisodeIdentity, key RatingKey, wanted string) []string {
	if f.StoredTitles == nil {
		return nil
	}
	own := f.StoredTitles[key]
	out := []string{}
	add := func(title string) {
		if title != "" && len(out) <= MaxTargetEpisodeTitles && title != wanted && !slices.Contains(own, title) && !slices.Contains(out, title) {
			out = append(out, title)
		}
	}
	for _, n := range slices.Sorted(maps.Keys(f.Episodes)) {
		add(f.Episodes[n])
	}
	for _, k := range slices.Sorted(maps.Keys(f.StoredTitles)) {
		if k != key {
			for _, title := range f.StoredTitles[k] {
				add(title)
			}
		}
	}
	if len(out) > MaxTargetEpisodeTitles {
		return nil
	}
	return out
}

// EpisodeIdentity contains only locally mirrored metadata. A missing entry is
// unknown, never evidence that a release belongs to the requested show.
type EpisodeIdentity struct {
	OtherShows map[string][]EpisodeNamesake
	Seasons    map[int]string
	// Episodes holds the requested season's other episode titles by number.
	Episodes map[int]string
	// StoredTitles holds titles and aliases across seasons, keyed by canonical episode.
	StoredTitles map[RatingKey][]string
	// Genres and Keywords hold the requested show's locally mirrored tags.
	Genres   []string
	Keywords []string
}

// EpisodeNamesake is a show whose own title matches a requested name, with
// its locally known title and medium metadata for the same season and episode.
type EpisodeNamesake struct {
	Year         int
	EpisodeTitle string
	Language     string
	Genres       []string
	Keywords     []string
	Upcoming     bool // The locally known series premiere date is in the future.
}
