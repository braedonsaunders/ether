package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/braedonsaunders/ether/internal/datafs"
)

const snapshotFreeReserve = 256 << 20

// copyCheckpointedSnapshot runs only against the startup pool, before it is
// shared. Close its idle connections and close the pinned connection before
// closing the raw source file. On POSIX a close of any descriptor on the
// source inode can release this process's SQLite locks on that inode.
//
// With background set, a file that cannot be cloned is not copied here.
// image then describes the checkpointed main file, which is the whole
// database while the exclusive lock is held, for a fenced copy later.
func copyCheckpointedSnapshot(ctx context.Context, db *sql.DB, path, tmp string, background *writeGate, upgradeReserve int64) (method, image string, err error) {
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return "", "", err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return "", "", err
	}
	// The pool keeps no other connection open on the file, and closes this
	// one with the checkout rather than keeping it for the next.
	if err := conn.Raw(func(dc any) error {
		if sc, ok := dc.(*stmtConn); ok {
			sc.retireWithCheckout()
		}
		return nil
	}); err != nil {
		_ = conn.Close()
		return "", "", err
	}
	var src *os.File
	defer func() {
		closeErr := conn.Close()
		if src != nil {
			closeErr = errors.Join(closeErr, src.Close())
		}
		err = errors.Join(err, closeErr)
	}()

	// Prefer the SQLite copy fallback promptly if readers or writers pin
	// the WAL. This timeout applies only to the connection we close below.
	if _, err := conn.ExecContext(ctx, `PRAGMA busy_timeout=0`); err != nil {
		return "", "", err
	}
	busy, _, _, err := walCheckpoint(ctx, conn, "TRUNCATE")
	if err != nil {
		return "", "", err
	}
	if busy != 0 {
		return "", "", ErrCheckpointBusy
	}
	// SQLite cannot checkpoint inside a write transaction. Acquire the
	// lock immediately afterwards and check for a writer in the gap.
	// BEGIN EXCLUSIVE blocks writers in WAL mode and also readers in
	// rollback-journal mode. Closing the connection releases the lock.
	if _, err := conn.ExecContext(ctx, `BEGIN EXCLUSIVE`); err != nil {
		return "", "", err
	}
	var seq int
	var name, file string
	if err := conn.QueryRowContext(ctx, `PRAGMA database_list`).Scan(&seq, &name, &file); err != nil {
		return "", "", err
	}
	if size, err := measureWAL(walFileOf(file)); err != nil {
		return "", "", err
	} else if size != 0 {
		return "", "", errors.New("WAL is no longer empty after checkpoint")
	}

	src, err = os.Open(path)
	if err != nil {
		return "", "", err
	}
	if err := cloneUpgradeSnapshot(src, tmp); err == nil {
		return "reflink", "", nil
	}
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", "", err
	}
	st, err := src.Stat()
	if err != nil {
		return "", "", err
	}
	if background != nil {
		if err := reserveFencedSnapshot(strings.TrimSuffix(tmp, ".tmp"), walFileOf(file), st.Size(), background.walBudget.Load(), upgradeReserve); err != nil {
			return "", "", err
		}
		// The copy itself is written after the server listens.
		image, err = snapshotImage(ctx, conn, st)
		return "background", image, err
	}
	if snapshotVolumeShort(tmp, st.Size()) {
		return "", "", errors.New("insufficient space for a full file copy")
	}
	dst, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", "", err
	}
	// Hide the file's WriterTo/ReaderFrom methods so the sequential path
	// uses the large buffer even on filesystems without kernel copy support.
	n, err := io.CopyBuffer(struct{ io.Writer }{dst}, snapshotReader{ctx, src}, make([]byte, 1<<20))
	if err == nil && n != st.Size() {
		err = fmt.Errorf("copied %d of %d database bytes", n, st.Size())
	}
	return "file copy", "", errors.Join(err, dst.Close())
}

func snapshotVolumeShort(path string, size int64) bool {
	_, free, err := datafs.Usage(filepath.Dir(path))
	return err == nil && free < size+snapshotFreeReserve
}

// fencedSnapshotSpace checks the copy and the WAL on their actual volumes.
// Free bytes already exclude the WAL on disk. Its remaining budget is
// headroom for background work, while client writes can still exceed it.
// Keep the existing free-space reserve and try the copy if capacity cannot
// be measured, as on some network filesystems.
// The boolean identifies a shortfall on the snapshot volume, where removing
// the previous snapshot may help.
func fencedSnapshotSpace(dst, wal string, size, budget, upgradeReserve int64, usage func(string) (int64, int64, error)) (bool, error) {
	dir := filepath.Dir(dst)
	var reserve int64
	if budget > 0 {
		written, err := measureWAL(wal)
		if err != nil {
			return false, nil
		}
		reserve = max(0, budget-written)
	}
	if walDir := filepath.Dir(wal); reserve > 0 && walDir != dir {
		same, err := datafs.SameVolumeChecked(dir, walDir)
		if err != nil {
			return false, nil
		}
		if !same {
			_, free, err := usage(walDir)
			if err != nil {
				return false, nil
			}
			if free < reserve {
				return false, &safetyCopySpaceError{missing: reserve - free, volume: walDir}
			}
			reserve = 0
		}
	}
	_, free, err := usage(dir)
	if err != nil {
		return false, nil
	}
	required := size + snapshotFreeReserve + reserve + upgradeReserve
	if free < required {
		return true, &safetyCopySpaceError{missing: required - free, volume: dir}
	}
	return false, nil
}

// reserveFencedSnapshot remeasures just before allocating the copy. On the
// snapshot volume, retiring the last upgrade's copy can make room, but
// keep it if even its whole file size would leave a known shortfall.
func reserveFencedSnapshot(dst, wal string, size, budget, upgradeReserve int64) error {
	short, err := fencedSnapshotSpace(dst, wal, size, budget, upgradeReserve, datafs.Usage)
	if !short {
		return err
	}
	spaceErr := err.(*safetyCopySpaceError)
	if old, statErr := os.Stat(dst); statErr == nil && old.Size() >= spaceErr.missing {
		_ = os.Remove(dst)
		_ = os.RemoveAll(dst + PreMigrateFilesSuffix)
		_, err = fencedSnapshotSpace(dst, wal, size, budget, upgradeReserve, datafs.Usage)
	}
	return err
}

type safetyCopySpaceError struct {
	missing int64
	volume  string
}

func (e *safetyCopySpaceError) Error() string {
	return fmt.Sprintf("the upgrade safety copy needs %d more free bytes on %s", e.missing, e.volume)
}

type snapshotReader struct {
	ctx context.Context
	src *os.File
}

func (r snapshotReader) Read(buf []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(buf)
}
