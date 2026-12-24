package keep

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// GrabOutcome is how an NZB download ended.
type GrabOutcome string

const (
	// GrabUnclear: it left, and no answer was recorded. After a crash that
	// is all Ether can know, and it stays so.
	GrabUnclear GrabOutcome = ""
	// GrabSaved: the vault has the NZB.
	GrabSaved GrabOutcome = "saved"
	// GrabRefused: the indexer answered without an NZB.
	GrabRefused GrabOutcome = "refused"
	// GrabRejected: the NZB cannot be used.
	GrabRejected GrabOutcome = "rejected"
)

// GrabReceipt is what Keep remembers of one NZB download, for as long as the
// owner does not unblock the release. Whatever the outcome, Keep does not
// send that download again.
type GrabReceipt struct {
	ID         string
	IndexerID  string
	Outcome    GrabOutcome
	ContentKey string // the vault's key, once known
	SentAt     time.Time
	SettledAt  time.Time
}

// Grab is the permission for one NZB download, see core.KeepGrab. The
// indexer's client writes its receipt.
type Grab struct {
	ID    string
	store *Store
	used  atomic.Bool
}

var errGrabUsed = errors.New("keep: a permission is for one download")

var _ core.KeepGrab = (*Grab)(nil)

// NewGrab makes the permission for one download. Nothing is stored until the
// download leaves.
func (s *Store) NewGrab() *Grab { return &Grab{ID: rand.Text(), store: s} }

// Depart implements core.KeepGrab. Like any add it is fenced by the
// leadership, and it waits for another download of the same release that has
// not committed yet.
func (g *Grab) Depart(ctx context.Context, tx *sql.Tx, indexerID string, releaseIDs []string) error {
	if !g.used.CompareAndSwap(false, true) {
		return errGrabUsed
	}
	names := grabNames(releaseIDs)
	if indexerID == "" || len(names) == 0 {
		return errors.New("keep: a download needs a release")
	}
	at, err := g.store.WithTx(tx).DatabaseTime(ctx)
	if err != nil {
		return err
	}
	for _, name := range names {
		res, err := tx.ExecContext(ctx, `INSERT INTO keep_grabs(indexer_id,release_id,grab_id,sent_at) VALUES(?,?,?,?) ON CONFLICT DO NOTHING`, indexerID, name, g.ID, ms(at))
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return core.ErrKeepGrabbed
		}
	}
	return dispatchLeader(ctx, tx, g.store.pool, g.store.leader, g.store.epoch)
}

// Return implements core.KeepGrab.
func (g *Grab) Return(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM keep_grabs WHERE grab_id=?`, g.ID)
	return err
}

// SettleGrab records how a download ended. A late answer may still come after
// an Unkeep. ErrStale: there is no such receipt, or it says something else.
func (s *Store) SettleGrab(ctx context.Context, grabID string, outcome GrabOutcome, contentKey string) error {
	if outcome == GrabUnclear {
		return errors.New("keep: a download is settled with an outcome")
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		at, err := s.WithTx(tx).DatabaseTime(ctx)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE keep_grabs SET outcome=?,content_key=?,settled_at=? WHERE grab_id=? AND (outcome='' OR outcome=? AND content_key=?)`,
			outcome, contentKey, ms(at), grabID, outcome, contentKey)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return ErrStale
		}
		return nil
	})
}

// LookupGrab is the receipt of a release at an indexer, found under any of
// its identities, or ErrNotFound.
func (s *Store) LookupGrab(ctx context.Context, indexerID string, releaseIDs []string) (GrabReceipt, error) {
	where, args, ok := grabWhere(indexerID, releaseIDs)
	if !ok {
		return GrabReceipt{}, ErrNotFound
	}
	r := GrabReceipt{IndexerID: indexerID}
	var sent, settled int64
	err := s.db.QueryRowContext(ctx, `SELECT grab_id,outcome,content_key,sent_at,settled_at FROM keep_grabs WHERE `+where+` ORDER BY sent_at DESC,grab_id LIMIT 1`, args...).
		Scan(&r.ID, &r.Outcome, &r.ContentKey, &sent, &settled)
	if errors.Is(err, sql.ErrNoRows) {
		return GrabReceipt{}, ErrNotFound
	}
	if err != nil {
		return GrabReceipt{}, err
	}
	r.SentAt, r.SettledAt = fromMS(sent), fromMS(settled)
	return r, nil
}

// ForgetGrabs deletes the receipts of releases at an indexer, each under all
// its identities, so Keep may download them again.
func (s *Store) ForgetGrabs(ctx context.Context, indexerID string, releaseIDs []string) error {
	where, args, ok := grabWhere(indexerID, releaseIDs)
	if !ok {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM keep_grabs WHERE grab_id IN (SELECT grab_id FROM keep_grabs WHERE `+where+`)`, args...)
	return err
}

func grabWhere(indexerID string, releaseIDs []string) (string, []any, bool) {
	names := grabNames(releaseIDs)
	args := []any{indexerID}
	for _, name := range names {
		args = append(args, name)
	}
	return `indexer_id=? AND release_id IN (?` + strings.Repeat(",?", max(0, len(names)-1)) + `)`, args, len(names) > 0
}

// grabNames is what a receipt stores for a release's identities, in one order,
// so that two downloads lock them alike. Each is hashed: an identity that came
// with a request may be an address with a key in it.
func grabNames(ids []string) []string {
	var names []string
	for _, id := range ids {
		if id != "" {
			sum := sha256.Sum256([]byte(id))
			names = append(names, hex.EncodeToString(sum[:]))
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}
