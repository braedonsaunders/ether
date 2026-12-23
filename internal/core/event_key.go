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

// TitleEvent is what a live event's generated poster shows besides its name.
type TitleEvent struct {
	League string // picks the colour, so events of one league share it
	Label  string
}
