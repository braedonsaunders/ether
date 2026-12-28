package favorites

import (
	"cmp"
	"context"
	"database/sql"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// waiting returns the viewer's changes that are not stored yet (Options.Waiting). It is asked
// before the stored ones are read.
func (s *Service) waiting(viewerID int64) map[string]core.ListChange {
	if s.o.Waiting == nil {
		return nil
	}
	return s.o.Waiting.WaitingList(viewerID, core.FavoritesList)
}

// storeWaiting has them stored, before a change of the whole list.
func (s *Service) storeWaiting(ctx context.Context, viewerID int64) error {
	if s.o.Waiting == nil {
		return nil
	}
	return s.o.Waiting.StoreWaiting(ctx, viewerID, core.FavoritesList)
}

func waitingName(subject Subject) string { return string(subject.Kind) + "/" + subject.ID }

func subjectOf(name string) (Subject, bool) {
	kind, id, ok := strings.Cut(name, "/")
	return Subject{Kind(kind), id}, ok
}

// addWaitingTitles puts what waits for keys on what is stored of them.
func (s *Service) addWaitingTitles(waiting map[string]core.ListChange, keys []core.RatingKey, stored map[core.RatingKey]bool) {
	if len(waiting) == 0 {
		return
	}
	for _, key := range keys {
		if change, ok := waiting[waitingName(Subject{KindTitle, key.String()})]; ok {
			if delete(stored, key); change.On {
				stored[key] = true
			}
		}
	}
}

// withWaiting is the stored list with what waits: a new favorite is at its beginning.
func withWaiting(waiting map[string]core.ListChange, kind Kind, stored []Entry) []Entry {
	if len(waiting) == 0 {
		return stored
	}
	is := make(map[Subject]bool, len(stored))
	stored = slices.DeleteFunc(stored, func(entry Entry) bool {
		change, waits := waiting[waitingName(entry.Subject)]
		is[entry.Subject] = true
		return waits && !change.On
	})
	var added []Entry
	for name, change := range waiting {
		if subject, ok := subjectOf(name); ok && subject.Kind == kind && change.On && !is[subject] {
			added = append(added, Entry{subject, change.At})
		}
	}
	slices.SortFunc(added, func(a, b Entry) int {
		return cmp.Or(b.AddedAt.Compare(a.AddedAt), strings.Compare(a.Subject.ID, b.Subject.ID))
	})
	return append(added, stored...)
}

// ViewerChannelIDs is ChannelIDs with what the viewer has changed and what is not stored yet.
func ViewerChannelIDs(ctx context.Context, db *sql.DB, lists core.WaitingLists, viewerID int64, limit int) ([]string, error) {
	var waiting map[string]core.ListChange
	if lists != nil {
		waiting = lists.WaitingList(viewerID, core.FavoritesList)
	}
	if len(waiting) == 0 {
		return ChannelIDs(ctx, db, viewerID, limit)
	}
	stored, err := ChannelIDs(ctx, db, viewerID, 0)
	if err != nil {
		return nil, err
	}
	entries := make([]Entry, len(stored))
	for i, id := range stored {
		entries[i] = Entry{Subject: Subject{KindChannel, id}}
	}
	ids := make([]string, 0, len(stored))
	for _, entry := range withWaiting(waiting, KindChannel, entries) {
		ids = append(ids, entry.Subject.ID)
	}
	slices.Sort(ids)
	if limit > 0 {
		ids = ids[:min(limit, len(ids))]
	}
	return ids, nil
}
