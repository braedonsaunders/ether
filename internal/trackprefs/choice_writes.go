package trackprefs

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// KeepWaiting has the tracks that somebody chooses wait in lists while something else holds the
// database's only writer: the film goes on with them at once, and so does the next one.
func (s *Service) KeepWaiting(lists core.WaitingLists) {
	lists.KeepList(core.TrackChoiceList, func(ctx context.Context, tx *sql.Tx, user int64, change core.ListChange) error {
		target, kind, ok := choiceOf(change.Subject)
		if !ok {
			return nil
		}
		return storeChoice(ctx, tx, user, target, kind, storedValue{raw: change.Note, found: change.On}, change.At)
	})
	s.lists = lists
}

func storeChoice(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, user, target int64, kind string, choice storedValue, at time.Time) error {
	if !choice.found {
		_, err := db.ExecContext(ctx, `DELETE FROM trackprefs_memory WHERE user_id=? AND show_id=? AND kind=?`, user, target, kind)
		return err
	}
	_, err := db.ExecContext(ctx, `INSERT INTO trackprefs_memory VALUES(?,?,?,?,?) ON CONFLICT(user_id,show_id,kind) DO UPDATE SET choice=excluded.choice,updated_at=excluded.updated_at`, user, target, kind, choice.raw, at.Unix())
	return err
}

func choiceName(target int64, kind string) string { return strconv.FormatInt(target, 10) + "/" + kind }

func choiceOf(name string) (target int64, kind string, ok bool) {
	id, kind, _ := strings.Cut(name, "/")
	target, err := strconv.ParseInt(id, 10, 64)
	return target, kind, err == nil
}

// keepChoice stores a viewer's choice for a title, or takes it away when there is none.
func (s *Service) keepChoice(ctx context.Context, user, target int64, kind string, choice storedValue) error {
	var err error
	if s.lists == nil {
		err = storeChoice(ctx, s.db, user, target, kind, choice, time.Now())
	} else {
		err = s.lists.ChangeList(ctx, user, core.TrackChoiceList, core.ListChange{Subject: choiceName(target, kind), On: choice.found, At: time.Now().UTC(), Note: choice.raw})
	}
	if err == nil {
		s.invalidateChoices(ctx, user, target, kind)
	}
	return err
}

// waitingChoices returns the viewer's choices that are not stored yet, by choiceName. It is
// asked before the stored ones are read.
func (s *Service) waitingChoices(user int64) map[string]core.ListChange {
	if s.lists == nil {
		return nil
	}
	return s.lists.WaitingList(user, core.TrackChoiceList)
}
