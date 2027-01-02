package sessions

import (
	"context"
	"database/sql"
	"errors"
)

type xtreamLeaseKey struct {
	ref, target string
}

type xtreamLeaseWrite struct {
	xtreamLeaseKey
	viewer       int64
	peer, device string
	number       int64 // whose it is: larger for each later one of the key; 0 before it is written
	now, expires int64
}

func (s *lazyStreams) localXtreamLeases(ctx context.Context, viewer, now int64) (map[xtreamLeaseKey]xtreamLeaseWrite, error) {
	pending := s.broker.xtreamWrites.PendingValues()
	rows, err := s.db.QueryContext(ctx, `SELECT c.grant_reference,c.target,c.peer,c.device_id,c.created,c.expires
FROM sessions_xtream_connections c JOIN identity_grants g ON g.hash=c.grant_reference
WHERE c.viewer_id=? AND g.revoked=0 AND g.expires>?`, viewer, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	leases := make(map[xtreamLeaseKey]xtreamLeaseWrite)
	for rows.Next() {
		row := xtreamLeaseWrite{viewer: viewer}
		if err = rows.Scan(&row.ref, &row.target, &row.peer, &row.device, &row.number, &row.expires); err != nil {
			return nil, err
		}
		leases[row.xtreamLeaseKey] = row
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	for _, row := range pending {
		if row.viewer != viewer {
			continue
		}
		// Another grant can have been revoked since its pending admission.
		var valid bool
		if err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM identity_grants WHERE hash=? AND viewer_id=? AND revoked=0 AND expires>?)`, row.ref, viewer, now).Scan(&valid); err != nil {
			return nil, err
		}
		if stored := leases[row.xtreamLeaseKey]; valid && (row.number >= stored.number || stored.expires <= now) {
			leases[row.xtreamLeaseKey] = row
		}
	}
	return leases, nil
}

func (b *Broker) queuesXtream(db *sql.DB) bool { return b.xtreamWrites != nil && db == b.deps.DB }

// writeXtreamLease starts, renews or ends a lease, and returns its number.
func (b *Broker) writeXtreamLease(ctx context.Context, db *sql.DB, row xtreamLeaseWrite) (int64, error) {
	if !b.queuesXtream(db) {
		return b.saveSharedLease(ctx, db, row)
	}
	// One server, and the only one that writes: it counts by itself, and waits for nothing.
	b.xtreamWriteMu.Lock()
	defer b.xtreamWriteMu.Unlock()
	if row.number == 0 {
		b.xtreamNumber = max(row.now, b.xtreamNumber+1)
		row.number = b.xtreamNumber
	} else if later, ok := b.xtreamWrites.Pending(row.xtreamLeaseKey); ok && later.number > row.number {
		if later.expires > row.now {
			return row.number, nil
		}
		b.xtreamNumber = max(row.now, b.xtreamNumber+1) // the later one is over, this one goes on
		row.number = b.xtreamNumber
	}
	b.xtreamWrites.Enqueue(row.xtreamLeaseKey, row)
	return row.number, nil
}

const xtreamLeaseInsert = `INSERT INTO sessions_xtream_connections(grant_reference,viewer_id,target,peer,expires,device_id,created)
VALUES(?,?,?,?,?,?,?) ON CONFLICT(grant_reference,target) DO UPDATE SET peer=excluded.peer,expires=excluded.expires,device_id=excluded.device_id,created=`

// saveXtreamLease stores what the only server has numbered. A later one's row stays until
// that one is over.
func saveXtreamLease(ctx context.Context, db *sql.DB, row xtreamLeaseWrite) error {
	_, err := db.ExecContext(ctx, xtreamLeaseInsert+`excluded.created WHERE sessions_xtream_connections.created<=excluded.created OR sessions_xtream_connections.expires<=?`,
		row.ref, row.viewer, row.target, row.peer, row.expires, row.device, row.number, row.now)
	return err
}

// saveSharedLease writes for one of several servers. The database counts, since their clocks
// differ. Once another one has the row, this stream has it again only when that one is over.
// Until then it keeps the row from running out: the other server can have died, and nobody may
// take this stream for one that was left.
func (b *Broker) saveSharedLease(ctx context.Context, db *sql.DB, row xtreamLeaseWrite) (int64, error) {
	if row.number != 0 && row.expires <= row.now {
		_, err := db.ExecContext(ctx, `UPDATE sessions_xtream_connections SET expires=? WHERE grant_reference=? AND target=? AND created=?`,
			row.expires, row.ref, row.target, row.number)
		return row.number, err
	}
	const next = `CASE WHEN sessions_xtream_connections.created>=excluded.created THEN sessions_xtream_connections.created+1 ELSE excluded.created END`
	args := []any{row.ref, row.viewer, row.target, row.peer, row.expires, row.device, row.now}
	query := xtreamLeaseInsert + next
	if row.number != 0 {
		query = xtreamLeaseInsert + `CASE WHEN sessions_xtream_connections.created=? THEN sessions_xtream_connections.created ELSE ` + next + ` END
WHERE sessions_xtream_connections.created=? OR sessions_xtream_connections.expires<=?`
		args = append(args, row.number, row.number, row.now)
	}
	number := row.number
	err := db.QueryRowContext(ctx, query+` RETURNING created`, args...).Scan(&number)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = db.ExecContext(ctx, `UPDATE sessions_xtream_connections SET expires=? WHERE grant_reference=? AND target=? AND expires>? AND expires<?`,
			row.expires, row.ref, row.target, row.now, row.expires)
		return row.number, err
	}
	return number, err
}
