package keep

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A show belongs to the household: whoever may keep titles changes its policy
// for everyone, and only their own reason by a stop. What is written here takes
// effect at once for work that is under way (wanted); the episodes follow in
// the next pass (ReconcileShow).

// ShowEdit is what an edit changes of a kept show; nil leaves a part as it is.
type ShowEdit struct {
	Policy  *Policy // without Since: as it was, or from now if Future is new
	Feeds   *bool
	Auto    *bool
	Profile *string // for the episodes the show alone keeps
}

// KeepShow keeps a show for p, with what want asks for beside what of it is
// kept already: a press adds and never takes away. A nil want is the default
// (DefaultShowPolicy). The first press settles the profile.
func (s Service) KeepShow(ctx context.Context, p Principal, key core.RatingKey, want *Policy) (Keep, error) {
	if !p.allows("sources.manage") {
		return Keep{}, ErrForbidden
	}
	k := Keep{TitleKey: key, Scope: ScopeShow, Slot: AutoSlot}
	if _, err := s.Store.Find(ctx, key, ScopeShow, AutoSlot); errors.Is(err, ErrNotFound) {
		if k.Profile, err = s.profile(ctx, p, key); err != nil {
			return Keep{}, err
		}
	} else if err != nil {
		return Keep{}, err
	}
	policy := ShowPolicy{Policy: Policy{All: true, Future: true}, Feeds: true, Auto: true}
	if want != nil {
		policy.Policy = *want
	}
	return s.Store.keepShow(ctx, k, policy, p.reason())
}

// EditShow changes a kept show. revision is the keep's as it was shown: another
// edit since then is ErrStale.
func (s Service) EditShow(ctx context.Context, p Principal, key core.RatingKey, revision int64, e ShowEdit) (Keep, error) {
	if !p.allows("sources.manage") {
		return Keep{}, ErrForbidden
	}
	return s.Store.editShow(ctx, p, key, revision, e)
}

// ChooseEpisode says for an episode of a kept show, by itself, that it is kept
// or that it is not, whatever the policy says of its season.
func (s Service) ChooseEpisode(ctx context.Context, p Principal, show, episode core.RatingKey, on bool) error {
	if !p.allows("sources.manage") {
		return ErrForbidden
	}
	return s.Store.chooseEpisode(ctx, p, show, episode, on)
}

// UnkeepShow stops keeping a show for p and reports whether another person
// still keeps it. ErrNotFound when p had no part in it.
func (s Service) UnkeepShow(ctx context.Context, p Principal, key core.RatingKey) (stillKept bool, err error) {
	return s.unkeep(ctx, p, key, ScopeShow)
}

// showReady is nil once shows can be kept.
func (s *Store) showReady(ctx context.Context) error {
	ok, err := s.applied(ctx, "keep", everHeldStep, showReasonsStep, showPassStep)
	if err == nil && !ok {
		err = ErrPending
	}
	return err
}

// keepShow adds r to the show's reasons, making its keep if there is none. A
// show nobody keeps any more, whose episodes are still to go, is kept anew
// with what is asked for now.
func (s *Store) keepShow(ctx context.Context, k Keep, want ShowPolicy, r Reason) (out Keep, err error) {
	if k.TitleKey.Kind() != core.KindShow || !validReason(r.Reason) || r.Reason == ReasonMonitor {
		return Keep{}, errors.New("keep: expected a show and a person's reason")
	}
	woken := false
	err = s.tx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		if err := st.showReady(ctx); err != nil {
			return err
		}
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		if want.Future && want.Since.IsZero() {
			want.Since = at
		}
		monitor, err := json.Marshal(want)
		if err != nil {
			return err
		}
		now := ms(s.now())
		if out, err = scanKeep(tx.QueryRowContext(ctx, `INSERT INTO keep_titles(title_key,scope,slot,profile,monitor,created_at,updated_at) VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(title_key,scope,slot) DO UPDATE SET slot=excluded.slot RETURNING `+keepColumns, k.TitleKey, ScopeShow, cmp.Or(k.Slot, AutoSlot), k.Profile, string(monitor), now, now)); err != nil {
			return err
		}
		sh, err := st.readShow(ctx, out.ID)
		if err != nil {
			return err
		}
		if _, err := s.insertReason(ctx, tx, out, r, now, ""); err != nil {
			return err
		}
		next := want
		if sh.kept {
			next = sh.policy
			next.Policy = sh.policy.widened(want.Policy)
		} else if err := s.evidence(ctx, tx, EvidenceKeep(out.ID)); err != nil {
			return err
		}
		if woken, err = st.changeShow(ctx, sh, next, sh.profile, r); err != nil || !woken {
			return err
		}
		out, err = st.Get(ctx, out.ID)
		return err
	})
	if woken && err == nil {
		s.wake(ctx)
	}
	return out, err
}

// lockShow locks a kept show and reads it. One nobody keeps is ErrNotFound.
func (s *Store) lockShow(ctx context.Context, key core.RatingKey) (showRow, error) {
	if err := s.showReady(ctx); err != nil {
		return showRow{}, err
	}
	var id int64
	err := s.db.QueryRowContext(ctx, `SELECT id FROM keep_titles WHERE title_key=? AND scope='show' AND slot=?`+store.ForUpdate(store.DialectOf(s.pool)), key, AutoSlot).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return showRow{}, ErrNotFound
	}
	if err != nil {
		return showRow{}, err
	}
	sh, err := s.readShow(ctx, id)
	if err == nil && !sh.kept {
		err = ErrNotFound
	}
	return sh, err
}

func (s *Store) editShow(ctx context.Context, p Principal, key core.RatingKey, revision int64, e ShowEdit) (out Keep, err error) {
	woken := false
	err = s.tx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		sh, err := st.lockShow(ctx, key)
		if err != nil {
			return err
		}
		if sh.revision != revision {
			return ErrStale
		}
		next, profile := sh.policy, sh.profile
		if e.Policy != nil {
			next.Policy = *e.Policy
			if next.Future && next.Since.IsZero() {
				if next.Since = sh.policy.Since; !sh.policy.Future {
					if next.Since, err = st.DatabaseTime(ctx); err != nil {
						return err
					}
				}
			}
		}
		if e.Feeds != nil {
			next.Feeds = *e.Feeds
		}
		if e.Auto != nil {
			next.Auto = *e.Auto
		}
		if e.Profile != nil {
			if profile = *e.Profile; profile == "" {
				return errors.New("keep: a show needs a profile")
			}
		}
		if woken, err = st.changeShow(ctx, sh, next, profile, p.reason()); err != nil {
			return err
		}
		out, err = st.Get(ctx, sh.id)
		return err
	})
	if woken && err == nil {
		s.wake(ctx)
	}
	return out, err
}

// changeShow is the one way what a show wants is changed, for a press and an
// edit, with the show locked and read as sh. If something of what it wanted is
// taken away, the policy it had is kept until a pass has seen to it: only so
// can the pass tell what a person took away from what a corrected date did.
// Of several such edits before a pass the first counts. The change raises the
// revision, which stops a pass that is under way. It reports false if there is
// nothing to change; a show nobody kept is always looked at.
func (s *Store) changeShow(ctx context.Context, sh showRow, next ShowPolicy, profile string, by Reason) (bool, error) {
	was, err := json.Marshal(sh.policy)
	if err != nil {
		return false, err
	}
	now, err := json.Marshal(next)
	if err != nil {
		return false, err
	}
	same := string(was) == string(now) && sh.profile == profile
	if same && sh.kept {
		return false, nil
	}
	before, result := "", "changed"
	if sh.policy.narrows(next.Policy) {
		before, result = string(was), "narrowed"
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE keep_titles SET monitor=?,profile=?,narrowed=CASE WHEN narrowed='' THEN ? ELSE narrowed END,updated_at=? WHERE id=?`,
		string(now), profile, before, ms(s.now()), sh.id); err != nil {
		return false, err
	}
	if !same {
		if err := s.recordNow(ctx, HistoryEvent{Title: sh.key, Event: EventShowChanged, Result: result, Actor: by.actor()}); err != nil {
			return false, err
		}
	}
	return true, s.showChanged(ctx, sh.id)
}

// showChanged raises a show's revision and has it looked at.
func (s *Store) showChanged(ctx context.Context, id int64) error {
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	if err := changed(s.db.ExecContext(ctx, `UPDATE keep_titles SET revision=revision+1,looks=looks+1,look_at=? WHERE id=?`, ms(at), id)); err != nil {
		return err
	}
	tx, ok := s.db.(*sql.Tx)
	if !ok {
		return errors.New("keep: a show is changed in a transaction")
	}
	return s.notify(ctx, tx)
}

func (s *Store) chooseEpisode(ctx context.Context, p Principal, show, episode core.RatingKey, on bool) error {
	choice, event := choiceOff, EventSwitchedOff
	if on {
		choice, event = choiceOn, EventSwitchedOn
	}
	woken := false
	err := s.tx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		sh, err := st.lockShow(ctx, show)
		if err != nil {
			return err
		}
		m, err := st.readMember(ctx, sh.id, episode)
		if err != nil || m.choice == choice {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE keep_members SET choice=? WHERE show_id=? AND title_key=?`, choice, sh.id, episode); err != nil {
			return err
		}
		if err := st.recordNow(ctx, HistoryEvent{Title: episode, Event: event, Actor: p.ID}); err != nil {
			return err
		}
		woken = true
		return st.showChanged(ctx, sh.id)
	})
	if woken && err == nil {
		s.wake(ctx)
	}
	return err
}

// readMember reads an episode of a show; ErrNotFound for one it does not know.
func (s *Store) readMember(ctx context.Context, show int64, episode core.RatingKey) (memberRow, error) {
	m, err := scanMember(s.db.QueryRowContext(ctx, `SELECT `+memberColumns+` FROM keep_members WHERE show_id=? AND title_key=?`, show, episode))
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return m, err
}

// wanted is the one question before anything is done for a title that costs
// something or lasts: an add, a file selection, a settlement that binds, and
// every bind. A title a person keeps is. One only shows keep is as long as one
// of them is kept and wants it by its policy as it is now, not as the last pass
// left it: a stop and an edit take effect at once. The shows are read without
// a lock, for they come before their episodes in the lock order.
func (s *Store) wanted(ctx context.Context, id int64) (bool, error) {
	if ok, err := s.applied(ctx, "keep", showPassStep); err != nil || !ok {
		return err == nil, err
	}
	var title core.RatingKey
	var shows []int64
	if err := s.each(ctx, `SELECT k.title_key,r.source FROM keep_reasons r JOIN keep_titles k ON k.id=r.keep_id WHERE r.keep_id=? AND `+showOnlySQL, func(rows *sql.Rows) error {
		var source string
		err := rows.Scan(&title, &source)
		shows = append(shows, ShowOf([]Reason{{ReasonMonitor, source}}))
		return err
	}, id); err != nil || len(shows) == 0 {
		return err == nil, err
	}
	for _, show := range shows {
		sh, err := s.readShow(ctx, show)
		if err != nil {
			return false, err
		}
		m, err := s.readMember(ctx, show, title)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		if sh.kept && m.state != memberLeft && m.monitored(sh.policy.Policy) {
			return true, nil
		}
	}
	return false, nil
}

// eligible refuses a person's action on a title nothing may be done for.
func (s *Store) eligible(ctx context.Context, id int64) error {
	ok, err := s.wanted(ctx, id)
	if err == nil && !ok {
		err = ErrNotEligible
	}
	return err
}
