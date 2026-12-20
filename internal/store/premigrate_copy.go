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
func copyCheckpointedSnapshot(ctx context.Context, db *sql.DB, path, tmp string, background bool) (method, image string, err error) {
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
	wal, err := os.Stat(path + "-wal")
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return "", "", err
	case wal.Size() != 0:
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
	if background {
		// The copy is written after the server listens, and so is the
		// answer to a volume without room for it (finishFencedSnapshot).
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
