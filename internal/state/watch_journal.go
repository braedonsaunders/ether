package state

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The watch journal makes a queued watch write durable before it is
// acknowledged. ether.db cannot do that itself: a queued write exists
// because something else holds that database's writer.
//
// An action is committed to the journal, synced, and only then accepted.
// The worker later applies it to ether.db in one transaction with the watch
// row, its history and a receipt (state_watch_applied). The journal row goes
// once that commit is on disk too. A crash at any point therefore leaves an
// action in the journal, in ether.db, or in both; when it is in both, the
// receipt stops the replay from counting it again.
func init() {
	store.RegisterAfter("state_watch_journal", "state")
	store.Register("state_watch_journal", 1, `
CREATE TABLE state_watch_applied (
  user_id INTEGER NOT NULL,
  rating_key INTEGER NOT NULL,
  seq INTEGER NOT NULL,
  PRIMARY KEY (user_id, rating_key)
);
CREATE TABLE state_watch_journal (
  id INTEGER PRIMARY KEY,
  database_id TEXT NOT NULL
);`)
	// A viewer change first empties the journal of both viewers, so their
	// receipts have nothing left to guard.
	store.RegisterViewerTable("state", "state_watch_applied", "user_id", store.ViewerMergeDrop)
}

const (
	watchJournalVersion  = 1
	watchJournalMaxBytes = 64 << 20
	// watchReceiptPrune is how many obsolete receipts may gather before a
	// write clears them.
	watchReceiptPrune = 64
)

// errWatchNotDurable means a watch write was refused because it could not be
// saved. It has not been accepted.
var errWatchNotDurable = errors.New("state: watch change could not be saved")

// errWatchUnconfirmed means the save failed and could not be undone either,
// so the refused write may still be applied after a restart.
var errWatchUnconfirmed = errors.New("state: the outcome of the save is unknown")

// Replaced in tests to fail a sync or a journal commit.
var (
	syncWatchCommits   = store.SyncSQLiteCommits
	commitWatchJournal = (*sql.Tx).Commit
)

// errWatchApplied stops a replay of an action whose receipt is committed.
var errWatchApplied = errors.New("state: watch action already applied")

type watchJournal struct {
	db      *sql.DB
	primary string // the main database's file
}

// journaledWatch is one retained action. A coalesced position has no row.
type journaledWatch struct {
	key    progressKey
	seq    uint64
	action progressWrite
}

// journaledAction is the stored form of progressWrite. SQL accounting
// belongs to a request and is not kept.
type journaledAction struct {
	Kind             watchActionKind `json:"kind"`
	Offset           time.Duration   `json:"offset,omitempty"`
	Duration         time.Duration   `json:"duration,omitempty"`
	State            string          `json:"state,omitempty"`
	TimelineState    string          `json:"timelineState,omitempty"`
	At               int64           `json:"at"`
	Origin           Origin          `json:"origin"`
	SkipResume       bool            `json:"skipResume,omitempty"`
	DiscAuthored     bool            `json:"discAuthored,omitempty"`
	PublishLocalMark bool            `json:"publishLocalMark,omitempty"`
}

func encodeWatchAction(w progressWrite) ([]byte, error) {
	return json.Marshal(journaledAction{Kind: w.kind, Offset: w.offset, Duration: w.duration,
		State: w.state, TimelineState: w.timelineState, At: unixNano(w.at), Origin: w.origin,
		SkipResume: w.skipResume, DiscAuthored: w.discAuthored, PublishLocalMark: w.publishLocalMark})
}

func decodeWatchAction(raw []byte, seq uint64) (progressWrite, error) {
	var a journaledAction
	if err := json.Unmarshal(raw, &a); err != nil {
		return progressWrite{}, err
	}
	switch a.Kind {
	case watchProgress, watchScrobble, watchUnscrobble:
	default:
		return progressWrite{}, fmt.Errorf("unknown watch action %q", a.Kind)
	}
	w := progressWrite{kind: a.Kind, offset: a.Offset, duration: a.Duration, state: a.State,
		timelineState: a.TimelineState, at: unixTime(a.At), origin: a.Origin, skipResume: a.SkipResume,
		discAuthored: a.DiscAuthored, publishLocalMark: a.PublishLocalMark, seq: seq}
	if w.manual() {
		w.membershipSeq = seq
	}
	return w, nil
}

// openWatchJournal opens the journal beside db's file and returns the
// actions it holds, oldest first. A file that cannot be this database's
// journal is set aside so new writes can still be saved.
func openWatchJournal(ctx context.Context, db *sql.DB, primary string) (j *watchJournal, held []journaledWatch, setAside error, err error) {
	id, err := watchDatabaseID(ctx, db, primary)
	if err != nil {
		return nil, nil, nil, err
	}
	path := primary + store.WatchJournalSuffix
	j, held, err = loadWatchJournal(ctx, path, primary, id)
	if err == nil || !store.IsSQLiteDamaged(err) && !errors.Is(err, errForeignWatchJournal) {
		return j, held, nil, err
	}
	setAside = err
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := os.Rename(path+suffix, path+".unusable"+suffix); err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				return nil, nil, setAside, err
			}
			// A sidecar from an earlier file must not join this one.
			if err := os.Remove(path + ".unusable" + suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, nil, setAside, err
			}
		}
	}
	j, held, err = loadWatchJournal(ctx, path, primary, id)
	return j, held, setAside, err
}

// watchDatabaseID identifies the database whose writes a journal holds. It
// is part of the database, so a copy or an older snapshot of the same one
// still accepts the journal and a different one does not.
func watchDatabaseID(ctx context.Context, db *sql.DB, primary string) (string, error) {
	var id string
	read := func() error {
		return db.QueryRowContext(ctx, `SELECT database_id FROM state_watch_journal WHERE id=1`).Scan(&id)
	}
	err := read()
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := db.ExecContext(ctx, `INSERT INTO state_watch_journal(id, database_id) VALUES(1, ?) ON CONFLICT(id) DO NOTHING`, rand.Text()); err != nil {
			return "", err
		}
		err = read()
	}
	if err != nil {
		return "", err
	}
	// Losing this row to a power cut would orphan the journal. Sync it even
	// when it was already there: an earlier attempt may have failed here.
	return id, syncWatchCommits(primary)
}

var errForeignWatchJournal = errors.New("state: the watch journal belongs to another database or version")

func loadWatchJournal(ctx context.Context, path, primary, id string) (_ *watchJournal, held []journaledWatch, err error) {
	db, err := store.OpenSQLiteSidecar(path, watchJournalMaxBytes)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err != nil {
			db.Close()
		}
	}()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return nil, nil, err
	}
	switch version {
	case watchJournalVersion:
		var owner string
		err := tx.QueryRowContext(ctx, `SELECT database_id FROM journal`).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) || err == nil && owner != id {
			return nil, nil, errForeignWatchJournal
		}
		if err != nil {
			return nil, nil, err
		}
	case 0:
		if _, err := tx.ExecContext(ctx, `
CREATE TABLE journal (database_id TEXT NOT NULL);
CREATE TABLE accepted (
  seq INTEGER PRIMARY KEY,
  user_id INTEGER NOT NULL,
  rating_key INTEGER NOT NULL,
  action BLOB NOT NULL
);
PRAGMA user_version=1;`); err != nil {
			return nil, nil, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO journal(database_id) VALUES(?)`, id); err != nil {
			return nil, nil, err
		}
	default:
		return nil, nil, errForeignWatchJournal
	}
	rows, err := tx.QueryContext(ctx, `SELECT seq, user_id, rating_key, action FROM accepted ORDER BY seq`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var seq, user, key int64
		var raw []byte
		if err := rows.Scan(&seq, &user, &key, &raw); err != nil {
			return nil, nil, err
		}
		action, err := decodeWatchAction(raw, uint64(seq))
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %w", errForeignWatchJournal, err)
		}
		held = append(held, journaledWatch{key: progressKey{user, core.RatingKey(key)}, seq: uint64(seq), action: action})
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return &watchJournal{db: db, primary: primary}, held, nil
}

// write commits newly accepted actions and drops those they replace. The
// changes are on disk when it returns nil. An accepted request must not be
// abandoned halfway, so it takes no request context.
func (j *watchJournal) write(add []journaledWatch, drop []uint64) error {
	ctx := context.Background()
	tx, err := j.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := insertWatchActions(ctx, tx, add); err != nil {
		return err
	}
	for _, seq := range drop {
		if _, err := tx.ExecContext(ctx, `DELETE FROM accepted WHERE seq=?`, int64(seq)); err != nil {
			return err
		}
	}
	return commitWatchJournal(tx)
}

func insertWatchActions(ctx context.Context, tx *sql.Tx, actions []journaledWatch) error {
	for _, w := range actions {
		raw, err := encodeWatchAction(w.action)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO accepted(seq, user_id, rating_key, action) VALUES(?,?,?,?)`,
			int64(w.seq), w.key.user, int64(w.key.key), raw); err != nil {
			return err
		}
	}
	return nil
}

// rewrite replaces the journal's actions. Those left out must be committed
// to the main database already, or never have been accepted.
func (j *watchJournal) rewrite(actions []journaledWatch) error {
	if err := syncWatchCommits(j.primary); err != nil {
		return err
	}
	ctx := context.Background()
	tx, err := j.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM accepted`); err != nil {
		return err
	}
	if err := insertWatchActions(ctx, tx, actions); err != nil {
		return err
	}
	return commitWatchJournal(tx)
}

// retire removes actions whose outcome is committed to the main database.
// That commit is synced first: a power cut could otherwise undo it after
// the journal had already forgotten the action.
func (j *watchJournal) retire(seqs []uint64) error {
	if err := syncWatchCommits(j.primary); err != nil {
		return err
	}
	return j.write(nil, seqs)
}

// watchReceipts reads the last applied action of each viewer and title, and
// the newest of all.
func watchReceipts(ctx context.Context, db *sql.DB) (map[progressKey]uint64, uint64, error) {
	rows, err := db.QueryContext(ctx, `SELECT user_id, rating_key, seq FROM state_watch_applied`)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := make(map[progressKey]uint64)
	var newest uint64
	for rows.Next() {
		var user, key, seq int64
		if err := rows.Scan(&user, &key, &seq); err != nil {
			return nil, 0, err
		}
		out[progressKey{user, core.RatingKey(key)}] = uint64(seq)
		newest = max(newest, uint64(seq))
	}
	return out, newest, rows.Err()
}

// receipt records seq as applied inside the transaction that applies it, or
// reports that an earlier transaction already did. A title's actions are
// applied in seq order, so one row per title covers all of them.
func (p *pendingWrites) receipt(ctx context.Context, k progressKey, seq uint64) func(*sql.Tx) error {
	return func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO state_watch_applied(user_id, rating_key, seq) VALUES(?,?,?)
			ON CONFLICT(user_id, rating_key) DO UPDATE SET seq=excluded.seq WHERE state_watch_applied.seq<excluded.seq`,
			k.user, int64(k.key), int64(seq))
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return errWatchApplied
		}
		p.mu.Lock()
		floor := p.floor
		prune := floor >= p.pruned+watchReceiptPrune
		if prune {
			p.pruned = floor
		}
		p.mu.Unlock()
		if prune {
			_, err = tx.ExecContext(ctx, `DELETE FROM state_watch_applied WHERE seq<?`, int64(floor))
		}
		return err
	}
}

// ErrWatchWritesPending means a stopped server left accepted watch writes
// that only a running one can apply: that takes the owner's settings, the
// catalogue's title links, account sync and the event subscribers.
var ErrWatchWritesPending = errors.New("state: accepted watch changes are not written to the database yet; start Ether once to write them")

// CheckWatchJournal reports ErrWatchWritesPending before a stopped server's
// database is copied or replaced, when the copy would miss accepted writes.
// Nothing else may have the journal open.
func CheckWatchJournal(ctx context.Context, db *sql.DB) error {
	file, err := store.SQLiteFile(ctx, db)
	if err != nil || file == "" {
		return err
	}
	path := file + store.WatchJournalSuffix
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	id, err := watchDatabaseID(ctx, db, file)
	if err != nil {
		return err
	}
	j, held, err := loadWatchJournal(ctx, path, file, id)
	if errors.Is(err, errForeignWatchJournal) {
		return nil // never this database's to apply
	}
	if err != nil {
		return err
	}
	receipts, _, err := watchReceipts(ctx, db)
	if err := errors.Join(err, j.db.Close()); err != nil {
		return err
	}
	for _, w := range held {
		if w.seq > receipts[w.key] {
			return ErrWatchWritesPending
		}
	}
	return nil
}
