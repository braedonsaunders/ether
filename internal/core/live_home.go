package core

const (
	LiveHomeFavourites = "live-favourites"
	LiveHomeForYou     = "live-for-you"
	LiveHomeTrending   = "live-trending"

	// UpcomingEvents lists the events plugins' live event feeds have coming up.
	UpcomingEvents = "upcoming-events"
)

// Options of an Upcoming events row.
const (
	UpcomingEventsDays      = "days"
	UpcomingEventsLeagues   = "leagues"
	UpcomingEventsFavorites = "favorites"

	UpcomingEventsDefaultDays = 7
	UpcomingEventsMaxDays     = 14
)

// IsLiveHomeSource reports whether kind is a themed Live now row or the
// Upcoming events row. Each is one fixed Home row, not an editable title list.
func IsLiveHomeSource(kind string) bool {
	switch kind {
	case LiveHomeFavourites, LiveHomeForYou, LiveHomeTrending, UpcomingEvents,
		"live-popular", "live-top-rated", "live-new", "live-news", "live-events", "live-sports", "live-kids", "live-music", "live-talk":
		return true
	}
	return false
}
