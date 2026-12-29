package keep

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// Each reason of a show has a wish of its own (keep_reasons.policy): what of the
// show it is for, and since when. The show keeps what any of them wants. That sum
// is its policy (keep_titles.monitor), the only thing the passes and the jobs go
// by, and it is written wherever a wish is (changeShow).
//
// What lists want counts only while no person keeps the show: a list never adds to
// what somebody keeps. An approved request is the wish of the person who asked. That
// of a list which wants the show no more (ReasonLeft) is over, though it is still
// written down.

// wishes are what the reasons of a show want of it.
func (s *Store) wishes(ctx context.Context, show int64) (map[Reason]Policy, error) {
	out := map[Reason]Policy{}
	return out, s.each(ctx, `SELECT reason,source,policy FROM keep_reasons WHERE keep_id=?`, func(rows *sql.Rows) error {
		var r Reason
		var stored string
		if err := rows.Scan(&r.Reason, &r.Source, &stored); err != nil {
			return err
		}
		var wish ShowPolicy
		if err := json.Unmarshal([]byte(stored), &wish); err != nil {
			return fmt.Errorf("keep: a wish for show %d: %w", show, err)
		}
		out[r] = wish.Policy
		return nil
	}, show)
}

// wish says for a reason that the show has that it wants this of the show, and
// reports whether that is another wish than before. It is the caller's to have
// the show follow (changeShow).
func (s *Store) wish(ctx context.Context, show int64, r Reason, want Policy) (bool, error) {
	out, err := want.stored()
	if err != nil {
		return false, err
	}
	stored, err := json.Marshal(out)
	if err != nil {
		return false, err
	}
	n, err := changedRows(s.db.ExecContext(ctx, `UPDATE keep_reasons SET policy=? WHERE keep_id=? AND reason=? AND source=? AND policy<>?`, string(stored), show, r.Reason, r.Source, string(stored)))
	return n > 0, err
}

// since is a wish with the time that what is new counts from: as in the last one of
// the same person, or now if that is new to them.
func (p Policy) since(last Policy, now time.Time) Policy {
	if p.Future && p.Since.IsZero() {
		if p.Since = now; last.Future {
			p.Since = last.Since
		}
	}
	return p
}

// person reports whether the reason is a person's.
func (r Reason) person() bool { return r.Reason == ReasonOwner || r.Reason == ReasonRequest }

func anyPerson(wishes map[Reason]Policy) bool {
	for r := range wishes {
		if r.person() {
			return true
		}
	}
	return false
}

// together is what any of the people wants, or without any what any of the lists does.
func together(wishes map[Reason]Policy) (sum Policy) {
	people := anyPerson(wishes)
	for r, wish := range wishes {
		if r.person() == people && r.Reason != ReasonLeft {
			sum = sum.widened(wish)
		}
	}
	return sum
}

// rests reports whether a show with these wishes wants nothing, and keeps what it
// has for lists that it has left (showRow.left).
func rests(wishes map[Reason]Policy) bool {
	for r := range wishes {
		if r.Reason != ReasonLeft {
			return false
		}
	}
	return len(wishes) > 0
}

// pressed is the wish of r after a press that asks for want, of a show with these
// wishes. A press adds: to what r wanted already, and for the first person to what
// the show wants for lists. A list's is what the list says. What is new counts from
// at, or as before.
func (sh showRow) pressed(wishes map[Reason]Policy, r Reason, want Policy, at time.Time) Policy {
	mine, there := wishes[r]
	want = want.since(mine, at)
	switch {
	case there && r.person():
		return mine.widened(want)
	case r.person() && sh.kept && !sh.left && !anyPerson(wishes):
		return sh.policy.widened(want)
	}
	return want
}
