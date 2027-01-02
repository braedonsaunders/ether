package collections

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/networkindex"
	"github.com/braedonsaunders/ether/internal/store"
)

// readAheadFrom is how many members make a list a large one. A smaller one is saved in a
// moment however slow the disk is.
const readAheadFrom = 50

// readAhead reads what saving keys as the list id will read, before the save begins. A list
// is saved in one piece, so that nobody ever sees half of it. With some thousand titles on a
// slow disk that took half a minute, nearly all of it to read what depends on each title,
// and nobody could save anything meanwhile. SQLite has one writer at a time, PostgreSQL has
// many.
func (s *Service) readAhead(ctx context.Context, id int64, keys []core.RatingKey, unshared map[core.RatingKey]bool, sortKeys map[core.RatingKey]string) (changes int) {
	if store.DialectOf(s.db) != store.SQLite {
		return 0
	}
	old, err := readMemberRows(ctx, s.db, id)
	if err != nil || max(len(old), len(keys)) < readAheadFrom {
		return 0 // the save says what is wrong
	}
	plan := planMembers(old, keys, unshared, sortKeys)
	at := make(map[int64]core.RatingKey, len(old))
	for _, row := range old {
		at[row.pos] = row.key
	}
	titles := append([]core.RatingKey(nil), keys...)
	var changed, series []core.RatingKey
	for _, pos := range plan.deletes {
		if !plan.moving[pos] {
			titles = append(titles, at[pos])
		}
		changed = append(changed, at[pos])
	}
	for _, row := range plan.upserts {
		changed = append(changed, row.key)
	}
	for _, key := range changed {
		if key.Kind() != core.KindMovie && !key.IsPluginKey() {
			series = append(series, key)
		}
	}
	catalog.ReadAheadOfList(ctx, s.db, titles)
	store.ReadPages(ctx, s.db, `SELECT COUNT(*) FROM json_each(?) k CROSS JOIN collections_members m INDEXED BY collections_members_title ON m.key=k.value`, changed)
	networkindex.ReadAhead(ctx, s.db, series)
	return len(changed)
}

// saveTurns is how long the tries to save a list may hold SQLite's writer, one after the
// other. What one has read is in memory for the next, unless a busy server needed the room.
// Each rests as long as it held, so that who waits to save comes first. Nobody waits for
// more than the last, far below the 30 seconds after which a save fails.
var saveTurns = []time.Duration{
	time.Second, time.Second, time.Second, time.Second, time.Second, time.Second, time.Second, time.Second,
	2 * time.Second, 2 * time.Second, 2 * time.Second, 4 * time.Second, 4 * time.Second,
	8 * time.Second, 10 * time.Second, 10 * time.Second,
}

// saveWhole is from how many changes a list may need longer than the last turn although
// everything is in memory: 20,000 new series take 9 seconds on a fast machine. It would never
// be stored in turns, so one last try goes on until it is done.
const saveWhole = 5000

var (
	errTurnOver = errors.New("the save of a list has held the database for long enough")
	errSlowSave = errors.New("the list could not be saved: reading from the disk took too long")
)

// inShortTurns saves a list in one piece, and gives the database back when that takes too
// long: nothing of the try is kept, and it begins again after a rest. If the tries come to
// nothing the list stays as it was until its next refresh.
func (s *Service) inShortTurns(ctx context.Context, changes int, save func(ctx context.Context, turn time.Duration) (time.Time, []string, error)) (time.Time, []string, error) {
	if store.DialectOf(s.db) != store.SQLite {
		return save(ctx, 0)
	}
	for _, turn := range saveTurns {
		at, refs, err := save(ctx, turn)
		if !errors.Is(err, errTurnOver) {
			return at, refs, err
		}
		core.NoteProgress(ctx, 0)
		select {
		case <-time.After(turn):
		case <-ctx.Done():
			return time.Time{}, nil, context.Cause(ctx)
		}
	}
	if changes >= saveWhole {
		return save(ctx, 0)
	}
	return time.Time{}, nil, errSlowSave
}
