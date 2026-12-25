package releasepolicy

import (
	"cmp"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	PostedBeforeEpisode = "Posted before this episode was out. It is probably another show's."

	// episodePublicationGrace is how long before an episode's date its genuine
	// copies can appear: previews and leaks, and a catalogue's date that is some
	// weeks late.
	episodePublicationGrace = 30 * 24 * time.Hour

	// firstPostingYear is the first year a posting's date is believed.
	firstPostingYear = 2000
)

// EpisodePostedEarly reports whether r was posted too early to be a copy of an episode
// first shown on aired: long before that day, and in a year before its show began in
// showYear. A season that came out at once can have weekly dates in the catalogue, so
// the episode's own date does not tell alone. It cannot tell where a date is missing.
//
// A stored copy has the day it was stored (vault.ReleaseFor). It was posted no later,
// so what is too early by that day is too early.
func EpisodePostedEarly(r core.Release, aired time.Time, showYear int) bool {
	posted := cmp.Or(postingDate(r.UsenetDate), postingDate(r.PubDate))
	if aired.IsZero() || posted.IsZero() || showYear <= 0 || r.GrantedLocalFile() { // a file's own date is when it was written
		return false
	}
	return posted.Year() < showYear && posted.Before(aired.Add(-episodePublicationGrace))
}

// postingDate is at, or zero where a source gives a placeholder for a date it lacks.
func postingDate(at time.Time) time.Time {
	if at = at.UTC(); at.Year() < firstPostingYear {
		return time.Time{}
	}
	return at
}
