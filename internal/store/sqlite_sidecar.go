package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/braedonsaunders/ether/internal/datafs"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// WatchJournalSuffix names the journal of accepted watch writes kept beside
// a SQLite database (internal/state). Like SQLite's own -wal it belongs to
// that one database, and moves or is removed with it.
const WatchJournalSuffix = "-watch"

const sidecarPageSize = 4096

// SQLiteFile is the database file db has open, "" for PostgreSQL and for a
// database in memory.
func SQLiteFile(ctx context.Context, db *sql.DB) (string, error) {
	if db == nil || DialectOf(db) != SQLite {
		return "", nil
	}
	return sqlitePath(ctx, db)
}

// OpenSQLiteSidecar opens (creating if needed) a small database beside a
// main one, for records that must be on disk while the main database's
// writer is busy. It has its own file and connection, so it never waits at
// the main database's write gate. A commit has been synced when it returns.
//
// The connection holds the file exclusively: a second owner gets an error
// rather than a share of it. maxBytes bounds the file; a write that would
// pass it fails.
func OpenSQLiteSidecar(path string, maxBytes int64) (*sql.DB, error) {
	info, err := sqliteFilesystem(path)
	if err != nil {
		return nil, err
	}
	journalMode, synchronous := "WAL", "FULL"
	if datafs.SQLiteNeedsRollbackJournal(info) {
		journalMode, synchronous = "DELETE", "EXTRA"
	}
	// Only a missing file is opened here. Closing any descriptor of a
	// database drops the POSIX locks this process holds on it.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		err = f.Close()
	}
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	if err := protectDBFiles(path); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", sqliteFileURI(path)+"?mode=rw&_txlock=immediate"+
		"&_pragma=busy_timeout(2000)&_pragma=locking_mode(EXCLUSIVE)"+
		"&_pragma=journal_mode("+journalMode+")&_pragma=synchronous("+synchronous+")"+
		// On macOS a plain fsync leaves the data in the drive's cache.
		"&_pragma=fullfsync(1)&_pragma=checkpoint_fullfsync(1)"+
		"&_pragma=wal_autocheckpoint(256)&_pragma=journal_size_limit(1048576)"+
		fmt.Sprintf("&_pragma=max_page_count(%d)", maxBytes/sidecarPageSize))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// SyncSQLiteCommits puts every commit already made to the database file on
// disk. Under WAL with synchronous=NORMAL a commit survives the process but
// not a power cut until the WAL is synced; doing that here keeps the sync
// out of the write transaction. A missing WAL has been checkpointed, which
// syncs, and a rollback-journal database syncs every commit itself.
func SyncSQLiteCommits(file string) error {
	f, err := os.OpenFile(walFileOf(file), os.O_RDWR, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// IsSQLiteDamaged reports that the file is not a readable SQLite database.
func IsSQLiteDamaged(err error) bool {
	var dbErr *sqlite.Error
	if !errors.As(err, &dbErr) {
		return false
	}
	code := dbErr.Code() & 0xff
	return code == sqlite3.SQLITE_CORRUPT || code == sqlite3.SQLITE_NOTADB
}
