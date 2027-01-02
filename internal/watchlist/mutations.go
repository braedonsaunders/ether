package watchlist

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	traktWritesTable = "watchlist_trakt_writes"
	manualWrite      = "manual"
	sourceTrakt      = "trakt"
)

func init() {
	store.Register(traktWritesTable, 1, `
CREATE TABLE watchlist_trakt_writes(
	user_id INTEGER NOT NULL, item_key INTEGER NOT NULL, source TEXT NOT NULL,
	title TEXT NOT NULL, add_title INTEGER NOT NULL, revision TEXT NOT NULL,
	lease TEXT NOT NULL DEFAULT '', lease_until INTEGER NOT NULL DEFAULT 0,
	last_attempt INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(user_id,item_key)
);
CREATE INDEX watchlist_trakt_writes_retry ON watchlist_trakt_writes(user_id,source,last_attempt,item_key);
`)
	store.RegisterViewerTable(traktWritesTable, traktWritesTable, "user_id", store.ViewerMergeDrop)
}

type traktWriter interface {
	SetWatchlist(ctx context.Context, userID int64, title core.Title, add bool) (bool, error)
}

type MutationSource int

const (
	// MembershipWrite allows removing previously saved items even if they
	// can no longer be looked up in the catalogue.
	MembershipWrite MutationSource = iota
	// CatalogWrite requires a visible catalogue movie or show.
	CatalogWrite
)

type MutationResult struct {
	Saved bool
	// TraktPending says that Trakt has refused an earlier change, which Ether tries again.
	TraktPending bool
}

var (
	errInvalidWatchlistTitle = errors.New("invalid title")
	errWatchlistLookup       = errors.New("title lookup failed")
	errTraktWritesOff        = errors.New("Trakt watchlists are off")
)

// Mutate changes local membership; Trakt is told of this title behind the answer. Other
// imported sources remain authoritative on their next sync.
func (s *Service) Mutate(ctx context.Context, u *core.User, key core.RatingKey, add bool, source MutationSource) (MutationResult, error) {
	var result MutationResult
	if u == nil {
		return result, core.ErrUnauthorized
	}
	// A native personal video has no catalogue identity to put on a watchlist.
	if key.IsLocalFileKey() {
		return result, core.ErrNotFound
	}

	_, canPush := s.o.Trakt.(traktWriter)
	var title *core.Title
	if add || source == CatalogWrite {
		if s.o.Catalog == nil {
			return result, errWatchlistLookup
		}
		var err error
		title, err = s.o.Catalog.Get(ctx, key)
		if errors.Is(err, core.ErrNotFound) {
			return result, core.ErrNotFound
		}
		if err != nil {
			return result, fmt.Errorf("%w: %w", errWatchlistLookup, err)
		}
		if !s.allowed(ctx, u, title) {
			return result, core.ErrNotFound
		}
		if source == CatalogWrite && !traktTitle(title) {
			return result, errInvalidWatchlistTitle
		}
	}

	change := core.ListChange{Subject: key.String(), On: add, At: s.o.Now().UTC()}
	if title != nil {
		raw, err := json.Marshal(title)
		if err != nil {
			return result, err
		}
		change.Note = string(raw)
	}
	was, err := s.Contains(ctx, u.ID, key)
	if err != nil {
		return result, err
	}
	if err := s.changeList(ctx, u.ID, change); err != nil {
		return result, err
	}
	s.gen.Add(1)
	s.afterStored(changedTitle{viewer: u.ID, key: key, on: add, isNew: add && !was})
	result.Saved = add
	if canPush {
		// Nothing is tried, and so nothing is behind, while Trakt watchlists are off.
		on, err := s.traktWritesOn(ctx, s.db)
		result.TraktPending = err == nil && on && s.traktBehind(ctx, u.ID)
	}
	return result, nil
}

func removalTitle(ctx context.Context, tx *sql.Tx, uid int64, key core.RatingKey) (*core.Title, error) {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT title FROM watchlist_items WHERE user_id=? AND item_key=?
		ORDER BY CASE WHEN source='trakt' THEN 0 ELSE 1 END,source LIMIT 1`, uid, key).Scan(&raw)
	switch {
	case err == nil:
		var title core.Title
		if err := json.Unmarshal([]byte(raw), &title); err == nil {
			return &title, nil
		}
	case !errors.Is(err, sql.ErrNoRows):
		return nil, err
	}

	// A canonical movie or show key carries its Trakt lookup identity even
	// when the catalogue and the local watchlist no longer have a record.
	if key.TMDB() > 0 {
		switch key.Kind() {
		case core.KindMovie:
			return &core.Title{Key: key, Type: core.TypeMovie}, nil
		case core.KindShow:
			return &core.Title{Key: key, Type: core.TypeShow}, nil
		}
	}
	return nil, nil
}

// traktRemovalWaits reports whether a removal of key is sent to the
// viewer's Trakt watchlist. While the list is full, it is sent only for a
// title Ether knows is on Trakt (imported or accepted there), one whose
// removal already waits, or one whose add is on its way. Another waiting add
// of key is cancelled instead, and a title that is only in Ether has nothing
// to remove on Trakt. Removals take no slot, so this
// keeps them bounded by the viewer's Trakt list. Call it before the
// membership is removed.
func traktRemovalWaits(ctx context.Context, tx *sql.Tx, uid int64, key core.RatingKey, now time.Time) (bool, error) {
	var full bool
	err := tx.QueryRowContext(ctx, `SELECT list_full FROM watchlist_trakt_status WHERE user_id=?`, uid).Scan(&full)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !full) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	var onTrakt, sent bool
	err = tx.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM watchlist_items WHERE user_id=? AND item_key=? AND source='trakt'),
		EXISTS(SELECT 1 FROM watchlist_trakt_writes WHERE user_id=? AND item_key=? AND (add_title=0 OR lease_until>?))`,
		uid, key, uid, key, now.Unix()).Scan(&onTrakt, &sent)
	if err != nil || onTrakt || sent {
		return err == nil, err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM watchlist_trakt_writes WHERE user_id=? AND item_key=?`, uid, key)
	return false, err
}

// recordOnTrakt lists a title still on the viewer's Ether watchlist under the
// Trakt source, as the next import would, so that a later removal is known to
// concern Trakt. It has no source_ordinal until an import lists it. With
// ifRemovalWaits it does so only while a removal of the title waits.
func recordOnTrakt(ctx context.Context, tx *sql.Tx, uid int64, key core.RatingKey, ifRemovalWaits bool) error {
	query := `INSERT INTO watchlist_items(user_id,item_key,source,title,added)
		SELECT user_id,item_key,'trakt',title,added FROM watchlist_items WHERE user_id=? AND item_key=?`
	args := []any{uid, key}
	if ifRemovalWaits {
		query += ` AND EXISTS(SELECT 1 FROM watchlist_trakt_writes WHERE user_id=? AND item_key=? AND add_title=0)`
		args = append(args, uid, key)
	}
	_, err := tx.ExecContext(ctx, query+` ORDER BY source LIMIT 1 ON CONFLICT(user_id,item_key,source) DO NOTHING`, args...)
	return err
}

func traktTitle(title *core.Title) bool {
	return title != nil && (title.Type == core.TypeMovie || title.Type == core.TypeShow)
}

func queueTraktWrite(ctx context.Context, tx *sql.Tx, uid int64, key core.RatingKey, source, title string, add bool) (string, error) {
	revision := rand.Text()
	addTitle := 0
	if add {
		addTitle = 1
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO watchlist_trakt_writes(user_id,item_key,source,title,add_title,revision)
		VALUES(?,?,?,?,?,?) ON CONFLICT(user_id,item_key) DO UPDATE SET source=excluded.source,title=excluded.title,
		add_title=excluded.add_title,revision=excluded.revision,last_attempt=0
		WHERE excluded.source=?`, uid, key, source, title, addTitle, revision, manualWrite)
	return revision, err
}

// traktNotFoundMaxAttempts is how many not_found answers Trakt may give for
// the same unchanged change before Ether stops resending it on its own.
const traktNotFoundMaxAttempts = 3

// traktWriteID names one queued change: a new edit gets a new revision.
type traktWriteID struct {
	userID   int64
	key      core.RatingKey
	revision string
}

// traktNotFoundRecord is what Ether remembers in memory about a change Trakt
// does not know. There is no schema for it, so a restart starts the count over.
type traktNotFoundRecord struct {
	title    string // the stored title JSON the count belongs to
	attempts int
}

// traktWatchlistNotFound reports whether Trakt said it does not know the
// title. The trakt client reports this without being imported here.
func traktWatchlistNotFound(err error) bool {
	var notFound interface{ WatchlistNotFound() bool }
	return errors.As(err, &notFound) && notFound.WatchlistNotFound()
}

// traktNotFoundStopped reports whether Ether already stopped resending this
// unchanged change. A new revision or a changed stored title starts over.
func (s *Service) traktNotFoundStopped(id traktWriteID, title string) bool {
	s.traktMu.Lock()
	defer s.traktMu.Unlock()
	rec := s.traktNotFound[id]
	return rec != nil && rec.title == title && rec.attempts >= traktNotFoundMaxAttempts
}

// noteTraktNotFound counts one not_found answer for this change and returns
// the new count. A changed stored title (a corrected id) starts the count
// over.
func (s *Service) noteTraktNotFound(id traktWriteID, title string) int {
	s.traktMu.Lock()
	defer s.traktMu.Unlock()
	if s.traktNotFound == nil {
		s.traktNotFound = make(map[traktWriteID]*traktNotFoundRecord)
	}
	for old := range s.traktNotFound {
		if old.userID == id.userID && old.key == id.key && old.revision != id.revision {
			delete(s.traktNotFound, old)
		}
	}
	rec := s.traktNotFound[id]
	if rec == nil || rec.title != title {
		rec = &traktNotFoundRecord{title: title}
		s.traktNotFound[id] = rec
	}
	if rec.attempts < traktNotFoundMaxAttempts {
		rec.attempts++
	}
	return rec.attempts
}

func (s *Service) forgetTraktNotFound(id traktWriteID) {
	s.traktMu.Lock()
	delete(s.traktNotFound, id)
	s.traktMu.Unlock()
}

// Claim a single delivery before making the network call. A newer edit
// replaces the desired state while the lease keeps the two writes in order.
//
// While the viewer's Trakt watchlist is full (Trakt answered HTTP 420), a
// change that fails stays waiting, add or removal, and is not retried, and
// storeChange lets a new add through only once a day (traktFullAddDue): the others wait
// without asking. The first write Trakt takes for the viewer, a removal or
// that add, clears the mark and sends what waits (flushTraktWritesLater). An
// add Trakt refuses waits, and the next one is due a day later. Nothing is sent while Trakt watchlists are
// off for the household.
//
// A change Trakt answers not_found for is resent a few times; then Ether
// stops sending it on its own. It stays saved and queued, a new edit or a
// corrected title id makes it eligible again, and other failures keep waiting
// as above.
func (s *Service) deliverTraktWrite(ctx context.Context, writer traktWriter, uid int64, key core.RatingKey, revision string) (linked, pending bool, err error) {
	if on, err := s.traktWritesOn(ctx, s.db); err != nil || !on {
		if err == nil {
			err = errTraktWritesOff
		}
		return false, true, err
	}
	lease := rand.Text()
	now := s.o.Now()
	var raw string
	var add bool
	err = s.db.QueryRowContext(ctx, `UPDATE watchlist_trakt_writes SET lease=?,lease_until=?,last_attempt=?
		WHERE user_id=? AND item_key=? AND revision=? AND lease_until<=? RETURNING title,add_title`,
		lease, now.Add(time.Minute).Unix(), now.Unix(), uid, key, revision, now.Unix()).Scan(&raw, &add)
	if errors.Is(err, sql.ErrNoRows) {
		s.forgetTraktNotFound(traktWriteID{userID: uid, key: key, revision: revision})
		err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM watchlist_trakt_writes WHERE user_id=? AND item_key=?)`, uid, key).Scan(&pending)
		return false, pending || err != nil, err
	}
	if err != nil {
		return false, true, err
	}

	id := traktWriteID{userID: uid, key: key, revision: revision}
	stopped := s.traktNotFoundStopped(id, raw)
	attempted := !stopped
	var title core.Title
	if attempted {
		err = json.Unmarshal([]byte(raw), &title)
		if err == nil {
			pushCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			linked, err = writer.SetWatchlist(pushCtx, uid, title, add)
			cancel()
			if err != nil && traktWatchlistNotFound(err) {
				attempts := s.noteTraktNotFound(id, raw)
				if attempts >= traktNotFoundMaxAttempts {
					stopped = true
					if attempts == traktNotFoundMaxAttempts {
						s.o.Logger.Warn("watchlist Trakt write stopped: Trakt does not know this title",
							"user", uid, "item", key, "attempts", attempts)
					}
				}
			}
		}
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	switch {
	case !attempted:
		// Already stopped for this unchanged save: keep it saved and queued
		// without sending it again.
	case err == nil:
		var done bool
		done, err = s.finishTraktWrite(finishCtx, uid, key, revision, lease, linked && add)
		// Trakt took the write: the list is no longer full. The waiting
		// changes go out once this one's lease is released below.
		if _, cleared := s.recordTraktWrite(finishCtx, uid, nil); cleared {
			defer s.flushTraktWritesLater(writer, uid)
		}
		if done {
			s.forgetTraktNotFound(id)
			return linked, false, nil
		}
		if err == nil {
			s.forgetTraktNotFound(id)
		}
	case ctx.Err() != nil:
		// The server is closing: Trakt did not refuse the change. It is
		// released below and waits for the next sync.
	case stopped:
		// This attempt answered not_found and the automatic resend stops here.
		// Record the refusal once; later passes stay quiet.
		s.recordTraktWrite(finishCtx, uid, err)
	default:
		s.recordTraktWrite(finishCtx, uid, err)
		if add && errors.Is(err, core.ErrTraktWatchlistFull) {
			dropped, dropErr := s.dropTraktAddPastBound(finishCtx, uid, key, revision, lease)
			if dropped {
				return linked, false, err
			}
			err = errors.Join(err, dropErr)
		}
	}
	_, releaseErr := s.db.ExecContext(finishCtx, `UPDATE watchlist_trakt_writes SET lease='',lease_until=0 WHERE user_id=? AND item_key=? AND lease=?`,
		uid, key, lease)
	if stopped && releaseErr == nil {
		// The automatic resend stopped for this unchanged save; the stop was
		// logged once above. Callers stay quiet on later passes.
		return linked, true, nil
	}
	return linked, true, errors.Join(err, releaseErr)
}

// retryDueTraktWrites retries the manual Trakt writes that are due, for
// the viewers that have any: a pass with watchlist sync off reads nothing
// per viewer.
func (s *Service) retryDueTraktWrites(ctx context.Context) {
	if _, ok := s.o.Trakt.(traktWriter); !ok {
		return
	}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT user_id FROM watchlist_trakt_writes WHERE source=? AND lease_until<=? ORDER BY user_id`, manualWrite, s.o.Now().Unix())
	if err != nil {
		s.o.Logger.Warn("watchlist could not read pending Trakt writes", "err", err)
		return
	}
	var users []int64
	for rows.Next() {
		var uid int64
		if err = rows.Scan(&uid); err != nil {
			break
		}
		users = append(users, uid)
	}
	if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
		s.o.Logger.Warn("watchlist could not read pending Trakt writes", "err", err)
		return
	}
	for _, uid := range users {
		if ctx.Err() != nil {
			return
		}
		s.retryTraktWrites(ctx, uid, manualWrite)
	}
}

// finishTraktWrite removes a change Trakt took from the queue and, for an
// add, records that the title is on Trakt. It reports false when a newer
// change replaced it.
func (s *Service) finishTraktWrite(ctx context.Context, uid int64, key core.RatingKey, revision, lease string, added bool) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `DELETE FROM watchlist_trakt_writes WHERE user_id=? AND item_key=? AND revision=? AND lease=?`,
		uid, key, revision, lease)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	if added {
		if err := recordOnTrakt(ctx, tx, uid, key, false); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	s.gen.Add(1)
	return true, nil
}

// dropTraktAddPastBound keeps an add Trakt refused at its limit in Ether only
// when more than traktPendingMax adds wait. An add can enter the queue past
// the bound while the full mark is briefly clear.
func (s *Service) dropTraktAddPastBound(ctx context.Context, uid int64, key core.RatingKey, revision, lease string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM watchlist_trakt_writes WHERE user_id=? AND item_key=? AND revision=? AND lease=?
		AND (SELECT COUNT(*) FROM watchlist_trakt_writes WHERE user_id=? AND add_title=1)>?`,
		uid, key, revision, lease, uid, traktPendingMax)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if n > 0 {
		s.o.Logger.Warn("watchlist Trakt list full and too many changes waiting, change kept in Ether only", "user", uid, "item", key)
	}
	return n > 0, err
}

func (s *Service) retryTraktWrites(ctx context.Context, uid int64, source string) {
	writer, ok := s.o.Trakt.(traktWriter)
	if !ok {
		return
	}
	// Nothing is retried while Trakt watchlists are off for the household or
	// while this viewer's Trakt watchlist is full.
	on, err := s.traktWritesOn(ctx, s.db)
	if err == nil && on {
		var st traktStatus
		st, err = s.traktStatus(ctx, uid)
		on = !st.Full
	}
	if err != nil || !on {
		if err != nil {
			s.o.Logger.Warn("watchlist could not read the Trakt write status", "user", uid, "err", err)
		}
		return
	}
	s.sendTraktWrites(ctx, writer, uid, source, 100)
}

// flushTraktWritesLater sends, in the background, every change waiting for
// the viewer's Trakt watchlist once a write has cleared its full mark. One
// flush runs per viewer at a time, for up to five minutes, and ends with the
// service (Close): what it has not sent keeps waiting for the next sync.
func (s *Service) flushTraktWritesLater(writer traktWriter, uid int64) {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if s.life.Err() != nil {
		return
	}
	if _, running := s.traktFlushing.LoadOrStore(uid, true); running {
		return
	}
	s.traktFlushes.Add(1)
	go func() {
		defer s.traktFlushes.Done()
		defer s.traktFlushing.Delete(uid)
		ctx, cancel := context.WithTimeout(s.life, 5*time.Minute)
		defer cancel()
		s.sendTraktWrites(ctx, writer, uid, "", math.MaxInt32)
	}()
}

// sendTraktWrites sends up to limit of the viewer's waiting changes from
// source (every source when empty), oldest attempt first, each once. It
// stops when Trakt says the list is full again or Trakt watchlists are
// switched off: the rest keep waiting. After any other failure it goes on
// with the next change.
func (s *Service) sendTraktWrites(ctx context.Context, writer traktWriter, uid int64, source string, limit int) {
	rows, err := s.db.QueryContext(ctx, `SELECT item_key,revision FROM watchlist_trakt_writes
		WHERE user_id=? AND (?='' OR source=?) AND lease_until<=? ORDER BY last_attempt,item_key LIMIT ?`,
		uid, source, source, s.o.Now().Unix(), limit)
	if err != nil {
		s.o.Logger.Warn("watchlist could not read pending Trakt writes", "err", err)
		return
	}
	type write struct {
		key      core.RatingKey
		revision string
	}
	var writes []write
	for rows.Next() {
		var w write
		if err = rows.Scan(&w.key, &w.revision); err != nil {
			break
		}
		writes = append(writes, w)
	}
	err = errors.Join(err, rows.Err(), rows.Close())
	if err != nil {
		s.o.Logger.Warn("watchlist could not read pending Trakt writes", "err", err)
		return
	}
	for _, w := range writes {
		if ctx.Err() != nil {
			return
		}
		if _, _, err := s.deliverTraktWrite(ctx, writer, uid, w.key, w.revision); err != nil {
			if errors.Is(err, errTraktWritesOff) {
				return
			}
			s.o.Logger.Warn("watchlist Trakt write pending", "user", uid, "item", w.key, "err", err)
			if errors.Is(err, core.ErrTraktWatchlistFull) {
				return
			}
		}
	}
}
