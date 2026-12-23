package keep

import (
	"context"
	"database/sql"
	"maps"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// What a person is told of a season that misses episodes (SeasonProgress.State),
// besides what it waits for (SeasonWaits*).
const (
	SeasonAdding    = "adding"    // a release is being got
	SeasonQueued    = "queued"    // it is about to be looked at
	SeasonElsewhere = "elsewhere" // what has no copy is not for this: a person's job or pick, a copy that was lost, another number
	SeasonOff       = "off"       // the show gets nothing by itself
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
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return nil, err
	}
	out := map[int]SeasonProgress{}
	without := map[int64]int{} // the season of each keep that has no copy
	by := showReason(sh.id)
	if err := s.each(ctx, `SELECT m.season,k.id,CASE WHEN b.hold_id IS NULL THEN 0 ELSE 1 END,m.airs_at,m.out FROM keep_members m JOIN keep_titles k ON k.title_key=m.title_key AND k.scope='title' AND k.slot=?
 JOIN keep_reasons r ON r.keep_id=k.id AND r.reason=? AND r.source=? JOIN keep_bindings b ON b.keep_id=k.id AND b.title_key=k.title_key WHERE m.show_id=?`, func(rows *sql.Rows) error {
		var n, held, aired int
		var id, airs int64
		err := rows.Scan(&n, &id, &held, &airs, &aired)
		if held == 0 && !(Member{AirsAt: fromMS(airs), Out: aired != 0}).Aired(now) {
			return err
		}
		p := out[n]
		if p.Wanted++; held != 0 {
			p.Held++
		} else {
			without[id] = n
		}
		out[n] = p
		return err
	}, sh.slot, by.Reason, by.Source, sh.id); err != nil {
		return nil, err
	}
	mine, err := s.Vacancies(ctx, slices.Collect(maps.Keys(without)))
	if err != nil {
		return nil, err
	}
	turn := map[int]bool{}
	for id := range mine {
		turn[without[id]] = true
	}
	for n, p := range out {
		switch {
		case p.Held == p.Wanted:
		case !sh.policy.Auto:
			p.State = SeasonOff
		case !turn[n]:
			p.State = SeasonElsewhere
		case n == 0:
			p.State = SeasonWaitsNothing
		default:
			p.State = SeasonQueued
		}
		out[n] = p
	}
	var rows []seasonState
	if err := s.each(ctx, `SELECT `+seasonColumns+` FROM keep_seasons WHERE show_key=?`, func(r *sql.Rows) error {
		st, err := scanSeason(r)
		rows = append(rows, st)
		return err
	}, show); err != nil {
		return nil, err
	}
	for _, st := range rows {
		p := out[st.season]
		if p.State != SeasonQueued && p.State != SeasonElsewhere {
			continue
		}
		adding := false
		for _, l := range st.leads {
			on, err := s.leadAtWork(ctx, l)
			if err != nil {
				return nil, err
			}
			adding = adding || on
		}
		switch {
		case adding:
			p.State = SeasonAdding
		case p.State == SeasonQueued && st.waits != "" && st.waits != SeasonWaitsAdd && st.waits != SeasonWaitsLead && st.waits != SeasonWaitsSearch:
			p.State, p.Until = st.waits, st.lookAt
		}
		out[st.season] = p
	}
	return out, nil
}
