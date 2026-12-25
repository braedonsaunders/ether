package frontend

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

// NewUpcomingEventsQuery reads the options an owner saved on the Upcoming
// events row.
func NewUpcomingEventsQuery(options map[string]string, now time.Time, limit int) UpcomingEventsQuery {
	q := UpcomingEventsQuery{Now: now, Days: UpcomingEventsDefaultDays, Limit: limit, FavoritesOnly: options[UpcomingEventsFavorites] == "true"}
	if days, err := strconv.Atoi(options[UpcomingEventsDays]); err == nil && days > 0 {
		q.Days = days
	}
	for name := range strings.SplitSeq(options[UpcomingEventsLeagues], ",") {
		if name = strings.TrimSpace(name); name != "" {
			q.Leagues = append(q.Leagues, name)
		}
	}
	return q
}

// EventText is how every app words an upcoming event.
type EventText struct {
	Title string
	Start time.Time // in now's time zone; zero when the feed gave none
	// When is the day and time, relative to now ("Tomorrow 7:30 PM").
	When string
	// Summary gives the league, time, venue and broadcasters.
	Summary string
	// PosterLabel is the line under the name on the generated poster.
	PosterLabel string
}

// DescribeEvent words an event for a client's language. Apps do not send their
// time zone, so times are in now's, which the summary names.
func DescribeEvent(event LiveEvent, now time.Time, lang string) EventText {
	locale := rowtext.Locale(lang)
	start, _ := time.Parse(time.RFC3339, event.Start)
	text := EventText{Title: event.Title}
	if text.Title == "" {
		text.Title = event.League.Name
	}
	posterTime := ""
	if !start.IsZero() {
		text.Start = start.In(now.Location())
		text.When = rowtext.EventTime(start, now, lang)
		posterTime = rowtext.EventPosterTime(start, now, lang)
	}
	league := event.League.Abbr
	if league == "" {
		league = event.League.Name
	}
	text.PosterLabel = joinNonEmpty(" · ", league, posterTime)

	var lines []string
	when := text.When
	if when != "" {
		when += " " + text.Start.Format("MST")
	}
	lines = append(lines, joinNonEmpty(" · ", event.League.Name, when))
	if event.Venue != "" {
		lines = append(lines, rowtext.Template("Venue: {venue}", "venue", event.Venue).Render(locale, "Venue: "+event.Venue))
	}
	var channels []string
	for _, broadcast := range event.Broadcasts {
		if name := strings.TrimSpace(broadcast.Name); name != "" && !slices.Contains(channels, name) {
			channels = append(channels, name)
		}
	}
	if len(channels) > 0 {
		names := strings.Join(channels, ", ")
		lines = append(lines, rowtext.Template("On {channels}", "channels", names).Render(locale, "On "+names))
	}
	text.Summary = joinNonEmpty("\n", lines...)
	return text
}

func joinNonEmpty(separator string, values ...string) string {
	return strings.Join(slices.DeleteFunc(slices.Clone(values), func(value string) bool { return value == "" }), separator)
}
