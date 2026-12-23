package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Vacancy is a kept film or episode a copy may be bound to that nobody added for
// it, as it was read.
type Vacancy struct {
	KeepID       int64
	TitleKey     core.RatingKey
	Profile      string
	About        Story
	KeepRevision int64
	revision     int64 // the binding's
}

// vacantSQL is the one rule for that, on keep_bindings b: it never had a copy,
// no job is at work on it and none of its adds is open, no pick waits or has
// failed, and it was not renumbered.
const vacantSQL = `NOT ` + everHeldSQL + ` AND CASE WHEN ` + currentRenumbered + ` THEN 1 ELSE 0 END=0
 AND NOT EXISTS(SELECT 1 FROM keep_jobs j WHERE j.keep_id=b.keep_id AND j.title_key=b.title_key AND (j.status IN ('queued','running','waiting')
  OR j.status='failed' AND j.reason='` + ReasonPicked + `' AND j.binding_revision=b.revision AND j.id=(SELECT MAX(id) FROM keep_jobs WHERE keep_id=b.keep_id AND title_key=b.title_key)))
 AND NOT EXISTS(SELECT 1 FROM keep_dispatches d WHERE d.keep_id=b.keep_id)`

// Vacancies are those of the keeps that a copy may be bound to.
func (s *Store) Vacancies(ctx context.Context, keeps []int64) (map[int64]Vacancy, error) {
	out := map[int64]Vacancy{}
	if ok, err := s.applied(ctx, "keep", everHeldStep, renumberStep); err != nil || !ok {
		return out, err
	}
	return out, inChunks(keeps, func(in string, args []any) error {
		return s.each(ctx, `SELECT k.id,k.title_key,k.profile,b.story,k.revision,b.revision FROM keep_titles k JOIN keep_bindings b ON b.keep_id=k.id AND b.title_key=k.title_key
 WHERE k.scope='title' AND k.id`+in+` AND `+vacantSQL, func(rows *sql.Rows) error {
			var v Vacancy
			var story string
			err := rows.Scan(&v.KeepID, &v.TitleKey, &v.Profile, &story, &v.KeepRevision, &v.revision)
			v.About = parseStory(story, "")
			out[v.KeepID] = v
			return err
		}, args...)
	})
}

// Fill is a file of a torrent Keep holds for a vacancy, proven as for any other
// binding: Binding has the file, its proof and the episode's release ID, Route
// the item it was read from.
type Fill struct {
	Vacancy
	Binding Binding
	Route   Route
}

// BindHeld binds titles of a show to files of the torrent content, which another
// title has bound already, and returns the keeps it bound. A page is one
// transaction, with one question to the show and one word to whoever listens. A
// title that is not as its vacancy says any more, that is not wanted, or that the
// show does nothing for by itself (filledBy), is left out. ErrStale: the torrent
// is not held as it was read. check is asked before anything is written.
func (s *Store) BindHeld(ctx context.Context, show int64, content string, fills []Fill, check func() error) (bound []int64, err error) {
	fills = slices.Clone(fills)
	slices.SortFunc(fills, func(a, b Fill) int { return cmp.Compare(a.KeepID, b.KeepID) })
	for page := range slices.Chunk(fills, showPage) {
		var ids []int64
		if err := s.WithLeaderTx(ctx, func(tx *sql.Tx) (err error) {
			ids, err = s.WithTx(tx).bindPage(ctx, show, content, page, check)
			return err
		}); err != nil {
			return bound, err
		}
		bound = append(bound, ids...)
	}
	return bound, nil
}

// bindPage locks as Publish does. No title of the page has a job to lock: one
// that got one since is no vacancy, and none can come while the titles are
// locked.
func (s *Store) bindPage(ctx context.Context, show int64, content string, page []Fill, check func() error) ([]int64, error) {
	var ids []int64
	for _, f := range page {
		ids = append(ids, f.KeepID)
	}
	if err := s.lockKeeps(ctx, ids); err != nil {
		return nil, err
	}
	if store.DialectOf(s.pool) == store.Postgres {
		if _, err := s.db.ExecContext(ctx, `SELECT 1 FROM keep_bindings WHERE keep_id IN (`+marks(len(ids))+`) ORDER BY keep_id,title_key FOR UPDATE`, anys(ids)...); err != nil {
			return nil, err
		}
	}
	sh, err := s.readShow(ctx, show)
	if err != nil {
		return nil, err
	}
	its, err := s.filledBy(ctx, sh, ids)
	if err != nil || len(its) == 0 {
		return nil, err
	}
	vacant, err := s.Vacancies(ctx, ids)
	if err != nil {
		return nil, err
	}
	not, err := s.unwanted(ctx, ids)
	if err != nil {
		return nil, err
	}
	page = slices.DeleteFunc(slices.Clone(page), func(f Fill) bool {
		return vacant[f.KeepID] != f.Vacancy || !slices.Contains(its, f.KeepID) || slices.Contains(not, f.KeepID)
	})
	if len(page) == 0 {
		return nil, nil
	}
	h, err := scanHold(s.db.QueryRowContext(ctx, `SELECT `+holdColumns+` FROM keep_holds WHERE protocol=? AND content_key=?`, core.ProtocolTorrent, content))
	if errors.Is(err, ErrNotFound) {
		return nil, ErrStale
	}
	if err != nil {
		return nil, err
	}
	for _, f := range page {
		if f.Binding.proof == nil {
			return nil, ErrStale
		}
		if live, _, err := s.lockLive(ctx, h, f.Binding); err != nil || !live {
			return nil, cmp.Or(err, ErrStale)
		}
	}
	if err := s.lockHolds(ctx, h.ID); err != nil {
		return nil, err
	}
	if err := s.lockHoldRoutes(ctx, h.ID); err != nil {
		return nil, err
	}
	if err := check(); err != nil {
		return nil, err
	}
	if err := s.seenAgain(ctx, h.ID, page); err != nil {
		return nil, err
	}
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return nil, err
	}
	ids = ids[:0]
	var events []HistoryEvent
	for _, f := range page {
		b := f.Binding
		b.KeepID, b.TitleKey, b.HoldID, b.BoundBy, b.BoundAt = f.KeepID, f.TitleKey, h.ID, BoundByMatch, s.now()
		b.KeepRevision, b.Revision = f.KeepRevision, f.revision
		if err := s.setChoice(ctx, b, 0); errors.Is(err, ErrStale) {
			continue // the file was chosen for another episode
		} else if err != nil {
			return nil, err
		}
		s.touchKeep(f.KeepID)
		ids = append(ids, f.KeepID)
		events = append(events, HistoryEvent{Title: f.TitleKey, Event: EventTied, Detail: HistoryDetail{Reason: string(BoundByMatch)}, Name: h.Name, Size: h.Size, Account: f.Route.ProviderID})
	}
	if len(ids) == 0 {
		return nil, nil
	}
	if err := s.refreshNeeds(ctx, ` WHERE b.keep_id IN (`+marks(len(ids))+`)`, anys(ids)...); err != nil {
		return nil, err
	}
	if err := s.evidence(ctx, s.db, EvidenceShow(show)); err != nil {
		return nil, err
	}
	return ids, s.record(ctx, at, events...)
}

// seenAgain stores the readings the page goes by, each item once. ErrStale if
// one of them is not held any more by a title that is bound to it: only that
// kept the item from being removed since it was read (ItemProtected).
func (s *Store) seenAgain(ctx context.Context, hold int64, page []Fill) error {
	type item struct{ provider, account, id string }
	seen := map[item]bool{}
	for _, f := range page {
		r := f.Route
		on := item{r.ProviderID, r.AccountFP, r.ItemID}
		if seen[on] {
			continue
		}
		seen[on] = true
		// Whose item it is stays as it was.
		err := s.db.QueryRowContext(ctx, `SELECT origin FROM keep_routes WHERE hold_id=? AND provider_id=? AND account_fp=? AND item_id=? AND status=?
 AND EXISTS(SELECT 1 FROM keep_bindings WHERE hold_id=?)`, hold, r.ProviderID, r.AccountFP, r.ItemID, RoutePresent, hold).Scan(&r.Origin)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrStale
		}
		if err != nil {
			return err
		}
		r.HoldID, r.Status = hold, RoutePresent
		if err := s.putRoute(ctx, r, nil); err != nil {
			return err
		}
	}
	return nil
}
