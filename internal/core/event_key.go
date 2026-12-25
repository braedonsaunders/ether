package core

import "hash/fnv"

// Upcoming live events take part of the KindLocal range that file ids never
// reach. An event has a string id, so its key is a hash of it: stable across
// nodes and restarts, and resolved against the schedule the server holds.
const (
	eventKeyBase int64 = 2_000_000_000_000
	eventKeySpan int64 = 2_000_000_000_000
)

// EventKey is the item key of a live event in apps that address items by number.
func EventKey(eventID string) RatingKey {
	h := fnv.New64a()
	_, _ = h.Write([]byte(eventID))
	return RatingKey(int64(KindLocal)*keyBase + eventKeyBase + int64(h.Sum64()%uint64(eventKeySpan)))
}

// IsEventKey reports whether k names an upcoming live event.
func (k RatingKey) IsEventKey() bool {
	p := k.payload()
	return k.Kind() == KindLocal && p >= eventKeyBase && p < eventKeyBase+eventKeySpan
}

// TitleEvent is what an app shows of a live event besides its name.
type TitleEvent struct {
	League     string // its id. It picks the poster's colour, so events of one league share it
	LeagueName string
	Short      string // the league's short name, else its name
	Kind       string // where an app says "Film": Short, or a word for "event" in the viewer's language
	Label      string // the line under the name on the generated poster: league and time
	StartsAt   string // RFC 3339 in UTC, "" when the feed gave no time
	About      string // the summary without the time, for a card whose app writes it itself
}
