package app

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/startup"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

// The switch to PostgreSQL leaves the watch journal behind, so it stops
// while accepted changes are only there and keeps the SQLite settings.
func TestDatabaseMoveSwitchRefusesUnwrittenWatchChanges(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	config := filepath.Join(dir, "config.json")
	if err := os.WriteFile(config, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := state.New(db, state.Options{PendingSQLite: true})
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Scrobble(ctx, 1, core.MovieKey(1)); err != nil {
		t.Fatal(err)
	}
	// Long enough for the worker to give up its last attempt.
	expiring, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := s.Close(expiring); err == nil {
		t.Fatal("close drained past a held writer")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	var log bytes.Buffer
	m := &databaseMove{dir: dir, log: slog.New(slog.NewTextHandler(&log, nil)), tracker: startup.NewTracker("test", time.Now), status: databaseMoveStatus{Kind: "move", State: "running", Stage: "restart"}}
	if err := m.switchOnline(ctx, &onlineSwitch{move: &store.OnlineMove{}}); err != nil {
		t.Fatal(err)
	}
	if st := m.snapshot(); st.State != "failed" || st.Message == "" {
		t.Fatalf("status = %+v, want a failed move", st)
	}
	// It has to stop for this reason, before the copy goes any further.
	if !strings.Contains(log.String(), state.ErrWatchWritesPending.Error()) {
		t.Fatalf("the switch failed for another reason:\n%s", log.String())
	}
	if raw, err := os.ReadFile(config); err != nil || string(raw) != "{}" {
		t.Fatalf("settings changed: %q, %v", raw, err)
	}
	db, err = store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := state.CheckWatchJournal(ctx, db); err == nil {
		t.Fatal("the accepted change is gone")
	}
}
