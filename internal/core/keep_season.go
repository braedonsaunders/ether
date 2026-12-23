package core

import "time"

// KeepSeasonEpisode is one kept episode a season search is ranked for, by the
// profile its own keep stores.
type KeepSeasonEpisode struct {
	Title   *Title
	Profile string
	// HomeSince is that of WithHomeSince for a film.
	HomeSince time.Time
}

// KeepSeasonReview is what one season search means for one kept episode. Err
// is that episode's own: one whose facts are not known withholds its own list,
// not the others'.
type KeepSeasonReview struct {
	KeepReview
	Err error
}
