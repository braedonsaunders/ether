package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

// Saves that waited when the server ended are taken up by the next start of this
// version, and never after an older one has run in between: it says so with the plain
// pid it leaves in the lock.
func TestLockKeepsWaitingSavesFromOlderVersions(t *testing.T) {
	ctx := t.Context()
	for name, between := range map[string]string{"this version": "", "an older one": "1\n"} {
		dir := t.TempDir()
		lock, err := acquireInstanceLock(dir)
		if err != nil {
			t.Fatal(err)
		}
		db, err := store.OpenPath(ctx, filepath.Join(dir, "ether.db"))
		if err != nil {
			t.Fatal(err)
		}
		s := state.New(db, state.Options{PendingSQLite: true})
		if _, err := s.ReplayNotebook(ctx, dir, nil); err != nil {
			t.Fatal(err)
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.RateExact(ctx, 1, core.MovieKey(7), 8); err != nil {
			t.Fatal(err)
		}
		file, err := os.ReadFile(filepath.Join(dir, state.NotebookName))
		if err != nil {
			t.Fatal(err)
		}
		_ = tx.Rollback()
		if err := s.Close(context.WithoutCancel(ctx)); err != nil {
			t.Fatal(err)
		}
		db.Close()
		lock.Release()
		// The process had ended before the save was stored.
		if err := os.WriteFile(filepath.Join(dir, state.NotebookName), file, 0o600); err != nil {
			t.Fatal(err)
		}
		if between != "" {
			if err := os.WriteFile(filepath.Join(dir, instanceLockName), []byte(between), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		lock, err = acquireInstanceLock(dir)
		if err != nil {
			t.Fatal(err)
		}
		if pid := readLockPID(lock.file); pid != os.Getpid() {
			t.Errorf("%s: pid %d in the lock", name, pid)
		}
		lock.Release()
		_, err = os.Stat(filepath.Join(dir, state.NotebookName))
		if there := err == nil; there != (between == "") {
			t.Errorf("%s: the saves are there: %t", name, there)
		}
		_, err = os.Stat(filepath.Join(dir, state.NotebookName+".old"))
		if aside := err == nil; aside != (between != "") {
			t.Errorf("%s: they are kept aside: %t", name, aside)
		}
	}
}
