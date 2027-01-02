package frontend

import (
	"cmp"
	"context"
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
	// Summary gives the league, time, venue and broadcasters. About leaves the time out.
	Summary, About string
	// Short is the league's short name, else its name. Kind is never empty: Short, or
	// a word for "event".
	Short, Kind string
	// PosterLabel is the line under the name on the generated poster.
	PosterLabel string
}

type viewerZoneKey struct{}

// WithViewerZone carries the time zone that a request names. Few apps do.
func WithViewerZone(ctx context.Context, zone string) context.Context {
	if zone == "" || zone == "Local" {
		return ctx
	}
	location, err := time.LoadLocation(zone)
	if err != nil {
		return ctx
	}
	return context.WithValue(ctx, viewerZoneKey{}, location)
}

// ViewerZone is the zone set by WithViewerZone, or the server's.
func ViewerZone(ctx context.Context) *time.Location {
	if location, ok := ctx.Value(viewerZoneKey{}).(*time.Location); ok {
		return location
	}
	return time.Local
}

// DescribeEvent words an event for a client's language. Its times are in now's
// zone, which the summary names.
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
	text.Short = cmp.Or(event.League.Abbr, event.League.Name)
	text.Kind = cmp.Or(text.Short, rowtext.Phrase("Event", locale))
	text.PosterLabel = joinNonEmpty(" · ", text.Short, posterTime)

	var lines []string
	when := text.When
	if when != "" {
		when += " " + text.Start.Format("MST")
	}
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
	about := joinNonEmpty("\n", lines...)
	text.Summary = joinNonEmpty("\n", joinNonEmpty(" · ", event.League.Name, when), about)
	text.About = joinNonEmpty("\n", event.League.Name, about)
	return text
}

func joinNonEmpty(separator string, values ...string) string {
	return strings.Join(slices.DeleteFunc(slices.Clone(values), func(value string) bool { return value == "" }), separator)
}
