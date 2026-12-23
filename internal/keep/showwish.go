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

// together is what any of the wishes wants.
func together(wishes map[Reason]Policy) (sum Policy) {
	for _, wish := range wishes {
		sum = sum.widened(wish)
	}
	return sum
}
