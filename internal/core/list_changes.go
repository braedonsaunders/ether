package core

import (
	"context"
	"database/sql"
	"time"
)

// ListChange puts a subject on a viewer's list of favorites, on the watchlist or among what
// they are not interested in, or takes it off. Note is what the list's package wants to know
// again when it is stored.
type ListChange struct {
	Subject string
	On      bool
	At      time.Time
	Note    string
}

// WaitingLists keeps changes of these lists while something else holds SQLite's only writer
// (state.State). They count from the moment they are given.
type WaitingLists interface {
	// KeepList sets how changes of a list are stored. It is called before anybody is served.
	KeepList(list string, store func(ctx context.Context, tx *sql.Tx, user int64, change ListChange) error)
	ChangeList(ctx context.Context, user int64, list string, change ListChange) error
	// WaitingList returns what waits, by its subject, and nil when nothing does. It is asked
	// before the list is read: what is stored in between is in both, the same.
	WaitingList(user int64, list string) map[string]ListChange
	// StoreWaiting stores what waits. A change of the whole list, such as a new order, waits
	// for the writer itself, and comes after it.
	StoreWaiting(ctx context.Context, user int64, list string) error
}

// The names of the lists.
const (
	FavoritesList     = "favorites"
	NotInterestedList = "not-interested"
	WatchlistList     = "watchlist"
	TrackChoiceList   = "tracks" // the languages and subtitles chosen for a title
	// FavoriteTitle is before a title's key in FavoritesList, which has people and channels
	// as well.
	FavoriteTitle = "title/"
)
