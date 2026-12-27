package keep

import (
	"context"
	"database/sql"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// An account that refused an add because it is full takes none before a time.
// That is about the account, not the title, so it is kept once, for every job of
// the household, in the transaction that settles the refusal, and the add counts
// as none. It ends at its time, when one of Keep's downloads there is over
// (freesRoom), and when somebody edits the accounts (AccountsEdited). It is known
// by the account's credential: another key is asked anew.
//
// Pauses before a send are not kept here. The provider layer knows them, and to
// ask it again sends nothing.
const roomStep = 46

func init() {
	store.Register("keep", roomStep, `
CREATE TABLE keep_account_full(
 credential_fp TEXT PRIMARY KEY,
 until BIGINT NOT NULL
);`)
}

// FullAccounts are those of the accounts with these credentials that are known
// to be full at now, each with the time until when.
func (s *Store) FullAccounts(ctx context.Context, credentials []string, now time.Time) (map[string]time.Time, error) {
	out := map[string]time.Time{}
	if len(credentials) == 0 {
		return out, nil
	}
	if ok, err := s.applied(ctx, "keep", roomStep); err != nil || !ok {
		return out, err
	}
	return out, s.each(ctx, `SELECT credential_fp,until FROM keep_account_full WHERE until>? AND credential_fp IN (`+marks(len(credentials))+`)`, func(rows *sql.Rows) error {
		var credential string
		var until int64
		err := rows.Scan(&credential, &until)
		out[credential] = fromMS(until)
		return err
	}, append([]any{ms(now)}, anys(credentials)...)...)
}

// NoRoom is the one question whether an account is left for an add: takers are
// the credentials of the accounts that take adds and that a title waits for, full
// those that are full and until when. It is zero while one of them has room, or
// if there is none at all, else the earliest time.
func NoRoom(takers []string, full map[string]time.Time) (until time.Time) {
	for _, credential := range takers {
		at := full[credential]
		if at.IsZero() {
			return time.Time{}
		}
		until = earliest(until, at)
	}
	return until
}

// inTheWay counts the jobs j that wait for their turn or for an account, most at most: with
// so many a list has nothing more begun. What waits for an account that is known to be full
// need not hold up what another one has room for, so it counts only while none of the takers
// has any. jobs is what follows FROM, and the caller has checked the step.
func (s *Store) inTheWay(ctx context.Context, takers []string, now time.Time, most int, jobs string, args ...any) (n int, err error) {
	full, err := s.FullAccounts(ctx, takers, now)
	if err != nil {
		return 0, err
	}
	if len(takers) > 0 && NoRoom(takers, full).IsZero() {
		jobs, args = jobs+notForFullSQL, append(slices.Clone(args), ms(now))
	}
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM `+jobs+` LIMIT `+strconv.Itoa(most)+`) w`, args...).Scan(&n)
	return n, err
}

// notForFullSQL leaves out the jobs j that wait for an account that is known to be full.
const notForFullSQL = ` AND NOT EXISTS(SELECT 1 FROM keep_identities i JOIN keep_account_full f ON f.credential_fp=i.credential_fp
 WHERE i.provider_id=j.wait_provider_id AND i.account_fp=j.wait_account_fp AND f.until>?)`

// noteFull keeps that the account is full until then, and removes what is over.
// The caller holds the leadership and has checked the step (locks.go).
func (s *Store) noteFull(ctx context.Context, credential string, until, at time.Time) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM keep_account_full WHERE until<=?`, ms(at)); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO keep_account_full(credential_fp,until) VALUES(?,?) ON CONFLICT(credential_fp) DO UPDATE SET until=excluded.until`, credential, ms(until))
	return err
}

// freesRoom reports that the open add d, whose row is still there, ends because a
// reading shows its download over: finished, failed or gone. Only one that a
// reading saw under way was a download (Motion), and what Keep says of its files
// makes no room.
func (s *Store) freesRoom(ctx context.Context, d Dispatch, in Settlement) (bool, error) {
	if !d.Charged || in.Receipt.Outcome != ReceiptNone || in.Reading.Item != ItemUsable && in.Reading.Item != ItemFailed && in.Reading.Item != ItemAbsent {
		return false, nil
	}
	if ok, err := s.applied(ctx, "keep", stallStep, roomStep); err != nil || !ok {
		return false, err
	}
	var seen bool
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(motion,'')<>'' FROM keep_dispatches WHERE dispatch_id=?`, d.ID).Scan(&seen)
	return seen, err
}

// hasRoom ends that the account is full, if it was, and with it that torrents to be
// put back there rest for that (their losses are told by wakeForRoom). The caller holds
// the leadership and has checked the step.
func (s *Store) hasRoom(ctx context.Context, credential, account string) (bool, error) {
	n, err := changedRows(s.db.ExecContext(ctx, `DELETE FROM keep_account_full WHERE credential_fp=?`, credential))
	if err != nil || n == 0 {
		return false, err
	}
	return true, s.repairsHaveRoom(ctx, `started=0 AND account_fp=?`, account)
}

const (
	waitsForAccount   = `status='waiting' AND park='' AND selection_stop='' AND wait_account_fp<>''`
	waitForAccountSQL = `SELECT id FROM keep_jobs WHERE ` + waitsForAccount
	// The warning's own time (flag_at) stays: nobody knows yet that there is room.
	wakeForAccount = `UPDATE keep_jobs SET wait_until=0,retry_at=0,due_at=0,revision=revision+1,updated_at=? WHERE ` + waitsForAccount + ` AND id`
	// Who has something of an edit of the accounts. With its adds spent a job waits for
	// nothing but accounts, also for one that another job's no keeps a torrent off for days
	// (match.decide).
	waitForAccountsSQL = `SELECT id FROM keep_jobs WHERE status='waiting' AND park='' AND selection_stop='' AND (wait_account_fp<>'' OR outcome='waiting' AND adds>=10)`
	wakeForAccounts    = `UPDATE keep_jobs SET wait_until=0,retry_at=0,due_at=0,revision=revision+1,updated_at=? WHERE status='waiting' AND park='' AND selection_stop='' AND id`
	firstForRoom       = waitForAccountSQL + ` AND due_at>? ORDER BY rank,CASE WHEN kind='season' THEN 1 ELSE 0 END,waiting_since,id LIMIT 1`
)

// wakeForRoom has the first title in line look again now that an account has
// room, by the rank of the jobs: people's before those of lists, a season's after
// the others, then the one that has waited longest, and none that is due already.
// The lost copies that wait for this account have their look in any case, the seasons
// if there is no such title. It has a transaction of its own (locks.go). Without it they come
// at their time.
func (s *Store) wakeForRoom(ctx context.Context, account string) {
	_, err := s.fenced(ctx, func(st *Store) (int64, error) {
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return 0, err
		}
		first, err := st.readIDs(ctx, firstForRoom, ms(at))
		if err != nil {
			return 0, err
		}
		var told int64
		if len(first) > 0 {
			ids, err := st.lockIDs(ctx, waitForAccountSQL+` AND id=?`, first[0])
			if err != nil {
				return 0, err
			}
			if told, err = st.byIDs(ctx, wakeForAccount, ids); err != nil {
				return 0, err
			}
		}
		if err := st.changeLosses(ctx, lossChange{where: `account_fp=? AND ` + waitsForRoomSQL, args: []any{account}}); err != nil || len(first) > 0 {
			return told, err
		}
		return 0, st.askForAccounts(ctx)
	})
	if err != nil {
		slog.Warn("keep: nobody was told that an account has room", "error", err)
		return
	}
	s.wake(ctx)
}

// askForAccounts is askAccounts now, in a caller's transaction.
func (s *Store) askForAccounts(ctx context.Context) error {
	if ok, err := s.applied(ctx, "keep", seasonTurnStep); err != nil || !ok {
		return err
	}
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	return s.changeSeasons(ctx, at, openToAccounts, waitsOnAccounts, SeasonWaitsAddsOff, SeasonWaitsAccount)
}

// AccountsEdited has the full accounts asked anew after somebody edited the
// accounts, and what waits for one look again, titles, lost copies and seasons,
// for another account may be there. All in one transaction, of the jobs' loop alone.
func (s *Store) AccountsEdited(ctx context.Context) (int, error) {
	return s.fenced(ctx, func(st *Store) (int64, error) {
		ids, err := st.lockIDs(ctx, waitForAccountsSQL) // all at once, in the order of their ids (locks.go)
		if err != nil {
			return 0, err
		}
		n, err := st.byIDs(ctx, wakeForAccounts, ids)
		if err != nil {
			return 0, err
		}
		if err := st.changeLosses(ctx, lossChange{where: waitsForRoomSQL}); err != nil {
			return 0, err
		}
		if err := st.askForAccounts(ctx); err != nil {
			return 0, err
		}
		if ok, err := st.applied(ctx, "keep", roomStep); err != nil || !ok {
			return n, err
		}
		// The leadership before the table (locks.go).
		if err := checkLeader(ctx, st.db.(*sql.Tx), st.pool, st.leader, st.epoch); err != nil {
			return 0, err
		}
		if _, err := st.db.ExecContext(ctx, `DELETE FROM keep_account_full`); err != nil {
			return 0, err
		}
		return n, st.repairsHaveRoom(ctx, `1=1`)
	})
}
