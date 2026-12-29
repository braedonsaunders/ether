package state

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// The lists that a person puts titles on have packages of their own: favourites, the
// watchlist, "not interested". Their changes wait in the queue like marks and ratings while
// something holds SQLite's only writer, and whoever reads a list asks for what waits as well.

const listKind = "list/" // before the name of a list and its subject in progressKey.own

func listSlot(user int64, list, subject string) progressKey {
	return progressKey{user: user, own: watchActionKind(listKind + list + "/" + subject)}
}

func (k progressKey) list() (list, subject string, ok bool) {
	rest, ok := strings.CutPrefix(string(k.own), listKind)
	if !ok {
		return "", "", false
	}
	return strings.Cut(rest, "/")
}

// onHome reports an entry of an own kind that changes what is on a viewer's Home.
func (k progressKey) onHome() bool {
	list, _, _ := k.list()
	return k.own != "" && k.own != watchRating && list != core.TrackChoiceList
}

var _ core.WaitingLists = (*State)(nil)

func (s *State) KeepList(list string, store func(ctx context.Context, tx *sql.Tx, user int64, change core.ListChange) error) {
	s.lists.Store(list, store)
	if s.pending != nil {
		s.pending.signal() // some may have waited for it
	}
}

func (s *State) listStore(list string) func(context.Context, *sql.Tx, int64, core.ListChange) error {
	store, _ := s.lists.Load(list)
	fn, _ := store.(func(context.Context, *sql.Tx, int64, core.ListChange) error)
	return fn
}

// ChangeList puts a subject on a viewer's list or takes it off.
func (s *State) ChangeList(ctx context.Context, user int64, list string, change core.ListChange) error {
	return s.writeOwn(ctx, listSlot(user, list, change.Subject), pendingWrite{hide: !change.On, about: change.Note, progress: progressWrite{at: change.At}})
}

func (s *State) WaitingList(user int64, list string) map[string]core.ListChange {
	if s == nil || s.pending == nil {
		return nil
	}
	s.pending.mu.Lock()
	defer s.pending.mu.Unlock()
	var out map[string]core.ListChange
	for k, w := range s.pending.entries {
		if k.user != user {
			continue
		}
		if of, subject, ok := k.list(); ok && of == list {
			if out == nil {
				out = make(map[string]core.ListChange)
			}
			out[subject] = core.ListChange{Subject: subject, On: !w.hide, At: w.progress.at, Note: w.about}
		}
	}
	return out
}

func (s *State) StoreWaiting(ctx context.Context, user int64, list string) error {
	var keys []progressKey
	for subject := range s.WaitingList(user, list) {
		keys = append(keys, listSlot(user, list, subject))
	}
	return s.storeOwnNow(ctx, keys)
}

func (s *State) storeListChange(ctx context.Context, tx *sql.Tx, k progressKey, w pendingWrite) error {
	list, subject, _ := k.list()
	store := s.listStore(list)
	if store == nil {
		return fmt.Errorf("state: nobody keeps the list %q", list)
	}
	return store(ctx, tx, k.user, core.ListChange{Subject: subject, On: !w.hide, At: w.progress.at, Note: w.about})
}

// waitingMarks returns what waits for the marks of titles that every page shows. The result
// puts it on the titles that are read after it.
func (s *State) waitingMarks(user int64) func(map[core.RatingKey]core.WatchStatus) {
	if s == nil || s.pending == nil {
		return func(map[core.RatingKey]core.WatchStatus) {}
	}
	favorites, excluded, listed := s.WaitingList(user, core.FavoritesList), s.WaitingList(user, core.NotInterestedList), s.WaitingList(user, core.WatchlistList)
	return func(out map[core.RatingKey]core.WatchStatus) {
		mark := func(changes map[string]core.ListChange, prefix string, set func(*core.WatchStatus, bool)) {
			for subject, change := range changes {
				id, ok := strings.CutPrefix(subject, prefix)
				key, err := core.ParseRatingKey(id)
				if status, asked := out[key]; ok && err == nil && asked {
					set(&status, change.On)
					out[key] = status
				}
			}
		}
		mark(favorites, core.FavoriteTitle, func(status *core.WatchStatus, on bool) { status.IsFavorite = on })
		mark(excluded, "", func(status *core.WatchStatus, on bool) { status.IsNotInterested = on })
		mark(listed, "", func(status *core.WatchStatus, on bool) { status.InWatchlist = on })
	}
}
