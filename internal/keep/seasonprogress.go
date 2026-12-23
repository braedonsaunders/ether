package keep

import (
	"context"
	"database/sql"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// What a person is told of a season that misses episodes (SeasonProgress.State),
// besides what it waits for (SeasonWaits*).
const (
	SeasonAdding = "adding" // a release is being got
	SeasonQueued = "queued" // it is about to be looked at
	SeasonOff    = "off"    // the show gets nothing by itself
)

// SeasonProgress is how far a kept show has come with a season.
type SeasonProgress struct {
	Held, Wanted int // of its kept episodes, which are out
	// State is why some still miss, "" when none does, and Until when that is
	// looked at again, zero if it is not known.
	State string
	Until time.Time
}

// seasonProgress is that of each season of which a kept show has an episode; none
// for a show nobody keeps. It is read from what is there, so it is never behind.
func (s *Store) seasonProgress(ctx context.Context, show core.RatingKey) (map[int]SeasonProgress, error) {
	if ok, err := s.applied(ctx, "keep", showPassStep, seasonTurnStep); err != nil || !ok {
		return nil, err
	}
	k, err := s.Find(ctx, show, ScopeShow, AutoSlot)
	if err != nil {
		if err == ErrNotFound {
			err = nil
		}
		return nil, err
	}
	sh, err := s.readShow(ctx, k.ID)
	if err != nil || !sh.kept {
		return nil, err
	}
	out := map[int]SeasonProgress{}
	by := showReason(sh.id)
	if err := s.each(ctx, `SELECT m.season,COUNT(*),COUNT(b.hold_id) FROM keep_members m JOIN keep_titles k ON k.title_key=m.title_key AND k.scope='title' AND k.slot=?
 JOIN keep_reasons r ON r.keep_id=k.id AND r.reason=? AND r.source=? JOIN keep_bindings b ON b.keep_id=k.id AND b.title_key=k.title_key WHERE m.show_id=? GROUP BY m.season`, func(rows *sql.Rows) error {
		var n int
		var p SeasonProgress
		err := rows.Scan(&n, &p.Wanted, &p.Held)
		switch {
		case p.Held == p.Wanted:
		case !sh.policy.Auto:
			p.State = SeasonOff
		case n == 0:
			p.State = SeasonWaitsNothing
		default:
			p.State = SeasonQueued
		}
		out[n] = p
		return err
	}, sh.slot, by.Reason, by.Source, sh.id); err != nil {
		return nil, err
	}
	return out, s.each(ctx, `SELECT `+seasonColumns+` FROM keep_seasons WHERE show_key=?`, func(rows *sql.Rows) error {
		st, err := scanSeason(rows)
		if p, ok := out[st.season]; ok && p.State == SeasonQueued {
			switch {
			case len(st.leads) > 0:
				p.State = SeasonAdding
			case st.waits != "" && st.waits != SeasonWaitsAdd && st.waits != SeasonWaitsLead && st.waits != SeasonWaitsSearch:
				p.State, p.Until = st.waits, st.lookAt
			}
			out[st.season] = p
		}
		return err
	}, show)
}
