//go:build linux || darwin

package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"time"
)

// Startup owns the directory lock and has not started any pool users yet.
// Flush committed WAL frames, then hold the startup pool's IMMEDIATE writer
// transaction while cloning. A writer between checkpoint and BEGIN makes
// the WAL nonempty again, in which case only SQLite may copy the image.
func cloneUpgradeSnapshot(ctx context.Context, db *sql.DB, path, tmp string) bool {
	if CheckpointFull(ctx, db) != nil {
		return false
	}
	src, err := os.Open(path)
	if err != nil {
		return false
	}
	// A raw close can release this process's POSIX locks on the database.
	// Keep the descriptor open until after SQLite releases its transaction.
	defer src.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false
	}
	defer tx.Rollback()
	if wal, err := os.Stat(path + "-wal"); err == nil {
		if wal.Size() != 0 {
			return false
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false
	}
	info, err := src.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < 100 {
		return false
	}
	if cloneDatabaseFile(ctx, src, tmp, info.Size()) != nil {
		return false
	}
	// clonefile also copies permissions and timestamps. Retention and the
	// tier migration's backup gate use the time the snapshot was created.
	now := time.Now()
	if os.Chmod(tmp, 0600) != nil || os.Chtimes(tmp, now, now) != nil {
		return false
	}
	dst, err := os.OpenFile(tmp, os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer dst.Close()
	st, err := dst.Stat()
	return err == nil && st.Size() == info.Size() && dst.Sync() == nil && ctx.Err() == nil
}
