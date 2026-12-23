package keep

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// lookAtSeason reads all that decides about a season, in one state of the
// database and without a request. The row comes as it is once the leads that are
// over are settled; writeSeason keeps that. accounts is when the household's
// accounts were last changed, as far as the leader knows. A show that is not
// kept, or gets nothing by itself, misses nothing.
func (s *Store) lookAtSeason(ctx context.Context, season seasonKey, adds bool, accounts time.Time) (st seasonState, f seasonFacts, show showRow, err error) {
	err = s.snapshot(ctx, func(in *Store) error {
		if st, err = in.readSeason(ctx, season); err != nil {
			return err
		}
		f = seasonFacts{adds: adds, accounts: accounts, edited: st.edited}
		if f.now, err = in.DatabaseTime(ctx); err != nil {
			return err
		}
		if err := in.settleLeads(ctx, &st, f.now); err != nil {
			return err
		}
		f.leads, f.tried = st.leads, st.tried
		var id int64
		switch err := in.db.QueryRowContext(ctx, `SELECT id FROM keep_titles WHERE scope='show' AND slot=? AND title_key=?`, AutoSlot, season.show).Scan(&id); {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		if show, err = in.readShow(ctx, id); err != nil || !show.kept || show.anew || !show.policy.Auto {
			return err
		}
		if err := in.readMissing(ctx, season, show, &f); err != nil || len(f.missing) == 0 {
			return err
		}
		st.newest = time.Time{}
		for _, e := range f.missing {
			if e.wait.Out.After(st.newest) {
				st.newest = e.wait.Out
			}
		}
		if err := in.readSearches(ctx, &st, &f, show); err != nil {
			return err
		}
		if f.held, err = in.heldPacks(ctx, season, show); err != nil || !adds {
			return err
		}
		return in.readOffers(ctx, season, &f)
	})
	return st, f, show, err
}

// settleLeads is settle with the leads' jobs and open adds as they are now.
func (s *Store) settleLeads(ctx context.Context, st *seasonState, now time.Time) error {
	if len(st.leads) == 0 {
		return nil
	}
	jobs, adding := map[int64]Job{}, map[int64]bool{}
	for _, l := range st.leads {
		j, err := s.Job(ctx, l.Job)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if err == nil {
			jobs[l.Job] = j
		}
		var open bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_dispatches WHERE job_id=?)`, l.Job).Scan(&open); err != nil {
			return err
		}
		adding[l.Job] = open
	}
	st.settle(jobs, adding, now)
	return nil
}

// readMissing reads the episodes of the season that the show misses and gets by
// itself: in its list and out, wanted, and free to be bound.
func (s *Store) readMissing(ctx context.Context, season seasonKey, show showRow, f *seasonFacts) error {
	by := showReason(show.id)
	var since int64 // the show is kept
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MIN(created_at),0) FROM keep_reasons WHERE keep_id=?`, show.id).Scan(&since); err != nil {
		return err
	}
	kept := fromMS(since)
	type member struct {
		memberRow
		taken int64 // when the show took it in
	}
	of := map[int64]member{}
	var ids []int64
	var bound int64
	if err := s.each(ctx, `SELECT k.id,r.created_at,b.bound_at,m.title_key,m.external_id,m.episode,m.airs_at,m.dated,m.out FROM keep_members m
 JOIN keep_titles k ON k.title_key=m.title_key AND k.scope='title' AND k.slot=? JOIN keep_reasons r ON r.keep_id=k.id AND r.reason=? AND r.source=?
 JOIN keep_bindings b ON b.keep_id=k.id AND b.title_key=k.title_key WHERE m.show_id=? AND m.season=? ORDER BY m.episode,m.title_key`, func(rows *sql.Rows) error {
		var id, at int64
		var dated, out int
		m := member{memberRow: memberRow{season: season.season}}
		err := rows.Scan(&id, &m.taken, &at, &m.key, &m.id, &m.episode, &m.airsAt, &dated, &out)
		m.dated, m.out = dated != 0, out != 0
		bound = max(bound, at)
		if (Member{AirsAt: fromMS(m.airsAt), Out: m.out}).Aired(f.now) {
			of[id], ids = m, append(ids, id)
		}
		return err
	}, show.slot, by.Reason, by.Source, show.id, season.season); err != nil || len(ids) == 0 {
		return err
	}
	vacant, err := s.Vacancies(ctx, ids)
	if err != nil {
		return err
	}
	ids = slices.DeleteFunc(ids, func(id int64) bool {
		v, ok := vacant[id]
		return !ok || v.About.Other(of[id].about()) // that one is on its way to another key
	})
	if len(ids) == 0 {
		return nil
	}
	its, err := s.filledBy(ctx, show, ids)
	if err != nil {
		return err
	}
	not, err := s.unwanted(ctx, ids)
	if err != nil {
		return err
	}
	pins, err := s.strictPins(ctx, season.show)
	if err != nil {
		return err
	}
	f.since = fromMS(max(bound, ms(f.edited)))
	for _, id := range ids {
		if !slices.Contains(its, id) || slices.Contains(not, id) {
			continue
		}
		m := of[id]
		// Without a date of its own it is out since a pass found it so, which kept
		// it then. One that the show began with was out before.
		out := fromMS(m.taken)
		if m.dated && !fromMS(m.airsAt).After(f.now) {
			out = fromMS(m.airsAt)
			if out.After(f.since) {
				f.since = out
			}
		} else if out.Before(kept.Add(showLookEvery)) {
			out = kept
		}
		f.missing = append(f.missing, missingEpisode{Vacancy: vacant[id], number: m.episode, wait: SeasonWait{Out: out, Kept: kept}, pinned: slices.Contains(pins, m.key)})
	}
	return nil
}

// strictPins are the titles whose release a strict pin chooses.
func (s *Store) strictPins(ctx context.Context, show core.RatingKey) (keys []core.RatingKey, err error) {
	err = s.each(ctx, `SELECT p.rating_key FROM resolver_pins p JOIN keep_members m ON m.title_key=p.rating_key JOIN keep_titles k ON k.id=m.show_id AND k.title_key=? WHERE p.fallback=0`, func(rows *sql.Rows) error {
		var key core.RatingKey
		err := rows.Scan(&key)
		keys = append(keys, key)
		return err
	}, show)
	return keys, err
}

// readSearches adds what the searches of the season say of when its episodes are
// due, and until when it is a person's. An episode that lost its counts with its
// keep, because the show was stopped and kept again, was part of the season's
// last search all the same if it was out by then.
func (s *Store) readSearches(ctx context.Context, st *seasonState, f *seasonFacts, show showRow) error {
	if ok, err := s.applied(ctx, "keep", seasonStep, seasonAutoStep); err != nil || !ok {
		return err
	}
	waits, err := s.SeasonWaits(ctx, st.show, st.season)
	if err != nil {
		return err
	}
	for i := range f.missing {
		e := &f.missing[i]
		w := waits[e.TitleKey]
		w.Out, w.Kept = e.wait.Out, e.wait.Kept
		if w.Searches == 0 && !w.Out.After(st.searched) && w.Kept.After(st.searched) && !st.searched.IsZero() {
			w.Searches, w.Searched = 1, st.searched
		}
		if e.wait = w; w.Searched.After(st.searched) {
			st.searched = w.Searched
		}
	}
	q, err := s.seasonStarts(ctx, st.seasonKey)
	if err != nil {
		return err
	}
	f.free = q.free(f.now)
	if q.runs(f.now) && !q.automatic {
		f.person = fromMS(q.started).Add(seasonDeadline)
	} else if at := fromMS(q.forPerson); q.forPerson != 0 && !f.now.Before(at) {
		f.person = at.Add(listForPerson)
	}
	return nil
}

// heldPacks are the torrents the show's episodes are bound to that can have
// others of the season, by their names, the last one first. One that somebody
// picked for a title alone is not among them.
func (s *Store) heldPacks(ctx context.Context, season seasonKey, show showRow) (contents []string, err error) {
	by := showReason(show.id)
	err = s.each(ctx, `SELECT content_key,name FROM keep_holds h WHERE id IN (SELECT b.hold_id FROM keep_reasons r JOIN keep_bindings b ON b.keep_id=r.keep_id
 WHERE r.reason='monitor' AND r.source=? AND b.bound_by<>?) AND protocol=? AND vault_key<>'' AND EXISTS(SELECT 1 FROM keep_routes WHERE hold_id=h.id AND status=?) ORDER BY id DESC`, func(rows *sql.Rows) error {
		var content, name string
		err := rows.Scan(&content, &name)
		if in := releaseparse.Parse(name).Seasons; severalEpisodes(name) && (len(in) == 0 || slices.Contains(in, season.season)) {
			contents = append(contents, content)
		}
		return err
	}, by.Source, BoundByPick, core.ProtocolTorrent, RoutePresent)
	return contents, err
}

// lacks reports whether the pack's stored file list has files of the show's
// episodes, but none for episode n. One whose files nobody can tell by their
// names has none for anyone, which says nothing.
func (p *Pack) lacks(n int) bool {
	return p != nil && p.Contents == PackKnown && len(p.KeptEpisodes) > 0 && !slices.Contains(p.KeptEpisodes, n)
}

// readOffers gives each missing episode the releases of its list from the
// season's last search that can still be got (listFor). A list made for another
// state of its keep, or for another episode, is none.
func (s *Store) readOffers(ctx context.Context, season seasonKey, f *seasonFacts) error {
	if ok, err := s.applied(ctx, "keep", seasonStep); err != nil || !ok {
		return err
	}
	var raw string
	var listed int64
	switch err := s.db.QueryRowContext(ctx, `SELECT releases,listed_at FROM keep_season_searches WHERE show_key=? AND season=?`, season.show, season.season).Scan(&raw, &listed); {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return err
	}
	if age := f.now.Sub(fromMS(listed)); raw == "" || age < 0 || age >= listFor {
		return nil
	}
	var found seasonReleases
	if json.Unmarshal([]byte(raw), &found) != nil {
		return nil // as good as none: the next search makes another
	}
	at := map[int64]*missingEpisode{}
	for i := range f.missing {
		at[f.missing[i].KeepID] = &f.missing[i]
	}
	return s.each(ctx, `SELECT keep_id,ranked,choices FROM keep_season_candidates WHERE show_key=? AND season=? AND ranked<>''`, func(rows *sql.Rows) error {
		var id int64
		var ranked, choices string
		if err := rows.Scan(&id, &ranked, &choices); err != nil {
			return err
		}
		e := at[id]
		if e == nil {
			return nil
		}
		var list seasonRanked
		var chosen []seasonChoice
		if json.Unmarshal([]byte(ranked), &list) != nil || json.Unmarshal([]byte(choices), &chosen) != nil || list.Keep != e.KeepRevision || list.Binding != e.revision || list.Profile != e.Profile || EpisodeOf(list.Episode).Other(e.About) {
			return nil
		}
		for _, c := range chosen {
			if c.Row < 0 || c.Row >= len(list.Eligible) || list.Eligible[c.Row].Row < 0 || list.Eligible[c.Row].Row >= len(found.Releases) {
				continue
			}
			row := list.Eligible[c.Row]
			r := found.Releases[row.Row]
			if r.Pack.lacks(e.number) {
				continue
			}
			o := seasonOffered{step: row.Step, pack: r.Pack != nil, onAccount: r.Held == HeldYes, pick: Pick{Version: 1, Source: r.Indexer, Release: row.Release,
				Content: r.Content, Target: c.Target, Name: r.Name, Size: r.Size, Private: r.Private, Episode: list.Episode, Language: r.Language}}
			if r.Raw != "" {
				o.pick.Name = r.Raw
			}
			e.offers = append(e.offers, o)
		}
		return nil
	}, season.show, season.season)
}
