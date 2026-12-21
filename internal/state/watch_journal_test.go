package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const watchCrashCode = 42

func openWatchFile(t *testing.T, dir string) *sql.DB {
	t.Helper()
	db, err := store.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func openWatchState(t *testing.T, db *sql.DB, opts Options) *State {
	t.Helper()
	opts.PendingSQLite = true
	s := New(db, opts)
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	if err := s.pending.unavailable(); err != nil {
		t.Fatal(err)
	}
	return s
}

func holdWatchWriter(t *testing.T, db *sql.DB) *sql.Tx {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	return tx
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func waitWatchIdle(t *testing.T, s *State) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	for idle := s.WatchWritesIdle(); idle != nil; idle = s.WatchWritesIdle() {
		select {
		case <-idle:
		case <-ctx.Done():
			t.Fatal("watch writes did not drain")
		}
	}
}

func scanInt(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	must(t, db.QueryRowContext(t.Context(), query, args...).Scan(&n))
	return n
}

func journalRows(t *testing.T, s *State) int {
	t.Helper()
	return scanInt(t, s.pending.journal.db, `SELECT COUNT(*) FROM accepted`)
}

func requireWatch(t *testing.T, s *State, user int64, key core.RatingKey, views int, offset time.Duration) {
	t.Helper()
	ws, err := s.Get(t.Context(), user, key)
	must(t, err)
	if ws.ViewCount != views || ws.ViewOffset != offset {
		t.Fatalf("user %d key %s: views=%d offset=%s, want %d and %s", user, key, ws.ViewCount, ws.ViewOffset, views, offset)
	}
}

func requirePlays(t *testing.T, db *sql.DB, key core.RatingKey, want int) {
	t.Helper()
	if n := scanInt(t, db, `SELECT COUNT(*) FROM state_history WHERE rating_key=? AND completed=1`, int64(key)); n != want {
		t.Fatalf("completed plays of %s = %d, want %d", key, n, want)
	}
}

func copyWatchFiles(t *testing.T, from, to, base string) {
	t.Helper()
	for _, suffix := range []string{"", "-wal"} {
		raw, err := os.ReadFile(filepath.Join(from, base+suffix))
		if errors.Is(err, fs.ErrNotExist) {
			_ = os.Remove(filepath.Join(to, base+suffix))
			continue
		}
		must(t, err)
		must(t, os.WriteFile(filepath.Join(to, base+suffix), raw, 0o600))
	}
}

// Each mode stops a real process at one point of an accepted write's life.
// The next start must show it at once, apply it once, and never again.
func TestAcceptedWatchWritesSurviveProcessExit(t *testing.T) {
	const dirEnv, modeEnv = "ETHER_TEST_WATCH_JOURNAL_DIR", "ETHER_TEST_WATCH_JOURNAL_MODE"
	mark, resume, chain := core.MovieKey(1), core.EpisodeKey(2, 1, 1), core.MovieKey(3)
	if dir := os.Getenv(dirEnv); dir != "" {
		watchJournalChild(t, dir, os.Getenv(modeEnv), mark, resume, chain)
		return
	}
	for _, mode := range []string{"held writer", "before commit", "after commit", "expired close", "clean close"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			exe, err := os.Executable()
			must(t, err)
			cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestAcceptedWatchWritesSurviveProcessExit$")
			cmd.Env = append(os.Environ(), dirEnv+"="+dir, modeEnv+"="+mode)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != watchCrashCode {
				t.Fatalf("child: %v\n%s", err, out)
			}

			if mode == "clean close" {
				// Before anything reopens and could tidy it.
				if n := savedWatchRows(t, dir); n != 0 {
					t.Fatalf("a clean close left %d journal rows", n)
				}
			}
			db := openWatchFile(t, dir)
			committed := scanInt(t, db, `SELECT COUNT(*) FROM state_watch`)
			want := map[string]int{"after commit": 1, "clean close": 3}[mode]
			if committed != want {
				t.Fatalf("rows committed before the exit = %d, want %d", committed, want)
			}
			check := func(s *State) {
				t.Helper()
				requireWatch(t, s, 1, mark, 1, 0)
				requireWatch(t, s, 1, resume, 0, 12*time.Minute)
				requireWatch(t, s, 1, chain, 1, 0)
			}
			held := openWatchState(t, db, Options{HoldWatchReplay: true})
			check(held)
			if n := held.PendingWatchWrites(); n != 3-want {
				t.Fatalf("recovered %d titles, want %d", n, 3-want)
			}
			held.StartWatchReplay()
			waitWatchIdle(t, held)
			must(t, held.Close(t.Context()))
			for range 2 {
				s := openWatchState(t, db, Options{})
				if s.PendingWatchWrites() != 0 || journalRows(t, s) != 0 {
					t.Fatalf("after replay: pending=%d journal=%d", s.PendingWatchWrites(), journalRows(t, s))
				}
				check(s)
				requirePlays(t, db, mark, 1)
				requirePlays(t, db, chain, 2) // watched, unwatched, watched again
				must(t, s.Close(t.Context()))
			}
		})
	}
}

func watchJournalChild(t *testing.T, dir, mode string, mark, resume, chain core.RatingKey) {
	db := openWatchFile(t, dir)
	s := openWatchState(t, db, Options{})
	ctx := t.Context()
	tx := holdWatchWriter(t, db)
	must(t, s.Scrobble(ctx, 1, mark))
	must(t, s.Progress(ctx, 1, resume, 12*time.Minute, time.Hour, "paused"))
	must(t, s.Scrobble(ctx, 1, chain))
	must(t, s.Unscrobble(ctx, 1, chain))
	must(t, s.Scrobble(ctx, 1, chain))
	switch mode {
	case "held writer":
	case "before commit":
		s.SetJournalGate(func(context.Context, *sql.Tx, int64) (int64, bool, error) {
			os.Exit(watchCrashCode)
			return 0, false, nil
		})
		must(t, tx.Rollback())
		waitWatchIdle(t, s)
		t.Fatal("the write committed")
	case "after commit":
		// Stop the worker so that nothing follows the commit.
		p := s.pending
		p.mu.Lock()
		p.waiting = true
		p.mu.Unlock()
		must(t, tx.Rollback())
		k := progressKey{1, mark}
		w := p.snapshot(1, []core.RatingKey{mark})[mark]
		must(t, p.apply(ctx, k, w))
	case "expired close":
		short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		if err := s.Close(short); err == nil {
			t.Fatal("close drained past a held writer")
		}
	case "clean close":
		must(t, tx.Rollback())
		must(t, s.Close(ctx))
		must(t, db.Close())
	}
	os.Exit(watchCrashCode)
}

// Concurrent viewers must see the same result after a restart as before it.
func TestConcurrentWatchWritesKeepTheirOrderAcrossRestart(t *testing.T) {
	const dirEnv = "ETHER_TEST_WATCH_ORDER_DIR"
	const viewers, titles = 6, 3
	read := func(s *State) map[string]core.WatchStatus {
		t.Helper()
		out := map[string]core.WatchStatus{}
		for user := int64(1); user <= viewers; user++ {
			for title := 1; title <= titles; title++ {
				ws, err := s.Get(t.Context(), user, core.MovieKey(int64(title)))
				must(t, err)
				out[fmt.Sprint(user, "/", title)] = ws
			}
		}
		return out
	}
	if dir := os.Getenv(dirEnv); dir != "" {
		db := openWatchFile(t, dir)
		s := openWatchState(t, db, Options{})
		holdWatchWriter(t, db)
		var wg sync.WaitGroup
		for user := int64(1); user <= viewers; user++ {
			for title := 1; title <= titles; title++ {
				wg.Go(func() {
					key := core.MovieKey(int64(title))
					for step := range 12 {
						var err error
						switch (step + int(user) + title) % 4 {
						case 0:
							err = s.Scrobble(t.Context(), user, key)
						case 1:
							err = s.Unscrobble(t.Context(), user, key)
						default:
							ctx := WithOrigin(t.Context(), Origin{Surface: "emby", SessionID: fmt.Sprint(step)})
							err = s.Progress(ctx, user, key, time.Duration(10+step)*time.Minute, time.Hour, "playing")
						}
						if err != nil {
							t.Error(err)
						}
					}
				})
			}
		}
		wg.Wait()
		raw, err := json.Marshal(read(s))
		must(t, err)
		must(t, os.WriteFile(filepath.Join(dir, "want.json"), raw, 0o600))
		if t.Failed() {
			return
		}
		os.Exit(watchCrashCode)
	}
	dir := t.TempDir()
	exe, err := os.Executable()
	must(t, err)
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestConcurrentWatchWritesKeepTheirOrderAcrossRestart$")
	cmd.Env = append(os.Environ(), dirEnv+"="+dir)
	if out, err := cmd.CombinedOutput(); cmd.ProcessState.ExitCode() != watchCrashCode {
		t.Fatalf("child: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "want.json"))
	must(t, err)
	var want map[string]core.WatchStatus
	must(t, json.Unmarshal(raw, &want))
	db := openWatchFile(t, dir)
	s := openWatchState(t, db, Options{HoldWatchReplay: true})
	if got := read(s); !reflect.DeepEqual(got, want) {
		t.Fatalf("recovered queue:\n got %+v\nwant %+v", got, want)
	}
	s.StartWatchReplay()
	waitWatchIdle(t, s)
	if got := read(s); !reflect.DeepEqual(got, want) {
		t.Fatalf("after replay:\n got %+v\nwant %+v", got, want)
	}
}

// The journal can hold an action the database has already applied, and the
// database can lose a commit the journal still holds.
func TestWatchJournalReplaysAgainstEitherDatabaseState(t *testing.T) {
	ctx, dir, saved := t.Context(), t.TempDir(), t.TempDir()
	key := core.MovieKey(7)
	db := openWatchFile(t, dir)
	s := openWatchState(t, db, Options{})
	must(t, store.CheckpointFull(ctx, db))
	copyWatchFiles(t, dir, saved, "ether.db")
	tx := holdWatchWriter(t, db)
	must(t, s.Scrobble(ctx, 1, key))
	copyWatchFiles(t, dir, saved, "ether.db-watch")
	must(t, tx.Rollback())
	waitWatchIdle(t, s)
	must(t, s.Close(ctx))

	t.Run("applied", func(t *testing.T) {
		// Even without the row the first replay wrote, the receipt holds.
		_, err := db.ExecContext(ctx, `DELETE FROM state_watch`)
		must(t, err)
		copyWatchFiles(t, saved, dir, "ether.db-watch")
		s := openWatchState(t, db, Options{})
		waitWatchIdle(t, s)
		requireWatch(t, s, 1, key, 0, 0)
		requirePlays(t, db, key, 1)
		// New writes to the title still count.
		must(t, s.Scrobble(ctx, 1, key))
		waitWatchIdle(t, s)
		requireWatch(t, s, 1, key, 1, 0)
		requirePlays(t, db, key, 2)
	})
	t.Run("commit lost", func(t *testing.T) {
		db := openWatchFile(t, saved)
		if n := scanInt(t, db, `SELECT COUNT(*) FROM state_watch`); n != 0 {
			t.Fatalf("saved database has %d rows", n)
		}
		s := openWatchState(t, db, Options{})
		waitWatchIdle(t, s)
		requireWatch(t, s, 1, key, 1, 0)
		requirePlays(t, db, key, 1)
	})
	t.Run("another database", func(t *testing.T) {
		other := t.TempDir()
		db := openWatchFile(t, other)
		_, err := db.ExecContext(ctx, `INSERT INTO state_watch_journal(id, database_id) VALUES(1, 'other')
			ON CONFLICT(id) DO UPDATE SET database_id=excluded.database_id`)
		must(t, err)
		copyWatchFiles(t, saved, other, "ether.db-watch")
		s := openWatchState(t, db, Options{})
		waitWatchIdle(t, s)
		requireWatch(t, s, 1, key, 0, 0)
		if _, err := os.Stat(filepath.Join(other, "ether.db-watch.unusable")); err != nil {
			t.Fatal(err)
		}
		must(t, s.Scrobble(ctx, 1, key))
	})
}

func TestWatchJournalForgetsRetiredViewers(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	db := openWatchFile(t, dir)
	_, err := db.ExecContext(ctx, `INSERT INTO auth_users(id, created_at, updated_at) VALUES(1, 0, 0),(2, 0, 0)`)
	must(t, err)
	opts := Options{RequireViewer: true}
	s := openWatchState(t, db, opts)
	key := core.MovieKey(9)

	// A fence returns only when the viewer's writes are applied and gone
	// from the journal, and refuses new ones.
	must(t, s.Scrobble(ctx, 1, key))
	release, err := s.FenceViewerWrites(ctx, 1, 0)
	must(t, err)
	requirePlays(t, db, key, 1)
	if n := scanInt(t, s.pending.journal.db, `SELECT COUNT(*) FROM accepted WHERE user_id=1`); n != 0 {
		t.Fatalf("fenced viewer still has %d journal rows", n)
	}
	if err := s.Scrobble(ctx, 1, key); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("write during the fence: %v", err)
	}
	_, err = db.ExecContext(ctx, `DELETE FROM auth_users WHERE id=1`)
	must(t, err)
	release(true)
	if err := s.Scrobble(ctx, 1, key); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("write after removal: %v", err)
	}

	// A viewer removed while the server was down cannot come back.
	tx := holdWatchWriter(t, db)
	must(t, s.Scrobble(ctx, 2, key))
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if err := s.Close(short); err == nil {
		t.Fatal("close drained past a held writer")
	}
	<-s.pending.done
	must(t, tx.Rollback())
	_, err = db.ExecContext(ctx, `DELETE FROM auth_users WHERE id=2`)
	must(t, err)
	s = openWatchState(t, db, opts)
	waitWatchIdle(t, s)
	requirePlays(t, db, key, 1)
	must(t, s.pending.retireApplied())
	if n := journalRows(t, s); n != 0 {
		t.Fatalf("journal still has %d rows", n)
	}
}

func TestWatchWritesAreRefusedWhenTheyCannotBeSaved(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	first, second := core.MovieKey(11), core.MovieKey(12)
	db := openWatchFile(t, dir)
	path := filepath.Join(dir, "ether.db"+store.WatchJournalSuffix)
	must(t, os.MkdirAll(filepath.Join(path, "blocked"), 0o700))
	s := New(db, Options{PendingSQLite: true})
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	if err := s.Scrobble(ctx, 1, first); !errors.Is(err, errWatchNotDurable) {
		t.Fatalf("scrobble without a journal: %v", err)
	}
	requireWatch(t, s, 1, first, 0, 0)

	// It is tried again without a restart.
	must(t, os.RemoveAll(path))
	s.pending.mu.Lock()
	s.pending.journalNext = time.Time{}
	s.pending.mu.Unlock()
	must(t, s.Scrobble(ctx, 1, first))
	waitWatchIdle(t, s)
	requirePlays(t, db, first, 1)

	// A full journal refuses the write that does not fit and keeps the rest.
	tx := holdWatchWriter(t, db)
	must(t, s.Scrobble(ctx, 1, first))
	limit := func(pages int) {
		t.Helper()
		_, err := s.pending.journal.db.ExecContext(ctx, fmt.Sprintf(`PRAGMA max_page_count=%d`, pages))
		must(t, err)
	}
	limit(1) // SQLite raises it to the current size
	large := WithHistoryTitle(ctx, &core.Title{Title: strings.Repeat("x", 1<<20)})
	if err := s.Scrobble(large, 1, second); !errors.Is(err, errWatchNotDurable) {
		t.Fatalf("scrobble into a full journal: %v", err)
	}
	requireWatch(t, s, 1, second, 0, 0)
	limit(watchJournalMaxBytes / 4096)
	must(t, s.Scrobble(ctx, 1, second))
	requireWatch(t, s, 1, first, 2, 0)
	must(t, tx.Rollback())
	waitWatchIdle(t, s)
	requirePlays(t, db, first, 2)
	requirePlays(t, db, second, 1)
	must(t, s.pending.retireApplied())
	if n := journalRows(t, s); n != 0 {
		t.Fatalf("journal still has %d rows", n)
	}
}

// An error of the database is not a verdict on the write.
func TestAcceptedWatchWriteOutlivesDatabaseErrors(t *testing.T) {
	db := openWatchFile(t, t.TempDir())
	s := openWatchState(t, db, Options{})
	failures := 1
	s.SetJournalGate(func(context.Context, *sql.Tx, int64) (int64, bool, error) {
		if failures > 0 {
			failures--
			return 0, false, errors.New("disk I/O error")
		}
		return 0, false, nil
	})
	key, other := core.MovieKey(21), core.MovieKey(22)
	must(t, s.Scrobble(t.Context(), 1, key))
	must(t, s.Scrobble(t.Context(), 1, other))
	waitWatchIdle(t, s)
	requirePlays(t, db, key, 1)
	requirePlays(t, db, other, 1)
}

func closeWithHeldWriter(t *testing.T, s *State, tx *sql.Tx) {
	t.Helper()
	short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := s.Close(short); err == nil {
		t.Fatal("close drained past a held writer")
	}
	<-s.pending.done
	must(t, tx.Rollback())
}

func savedWatchRows(t *testing.T, dir string) int {
	t.Helper()
	db, err := store.OpenSQLiteSidecar(filepath.Join(dir, "ether.db"+store.WatchJournalSuffix), watchJournalMaxBytes)
	must(t, err)
	defer db.Close()
	return scanInt(t, db, `SELECT COUNT(*) FROM accepted`)
}

// A stopped server's database is only copied when it has every accepted
// write. Applying one takes a running server, so the check changes nothing.
func TestCheckWatchJournalFindsUnwrittenChanges(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	db := openWatchFile(t, dir)
	must(t, CheckWatchJournal(ctx, db))
	if _, err := os.Stat(filepath.Join(dir, "ether.db"+store.WatchJournalSuffix)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a database without a journal got one: %v", err)
	}
	s := openWatchState(t, db, Options{})
	key := core.MovieKey(31)
	tx := holdWatchWriter(t, db)
	must(t, s.Scrobble(ctx, 1, key))
	closeWithHeldWriter(t, s, tx)
	if err := CheckWatchJournal(ctx, db); !errors.Is(err, ErrWatchWritesPending) {
		t.Fatalf("check = %v, want pending writes", err)
	}
	requirePlays(t, db, key, 0)
	s = openWatchState(t, db, Options{})
	waitWatchIdle(t, s)
	requirePlays(t, db, key, 1)
	must(t, s.Close(ctx))
	must(t, CheckWatchJournal(ctx, db))
}

// failWatchCommits makes journal commits report an error. reached says
// whether the data gets to disk anyway.
func failWatchCommits(t *testing.T, fail func(call int) (failed, reached bool)) {
	t.Helper()
	commit, calls := commitWatchJournal, 0
	commitWatchJournal = func(tx *sql.Tx) error {
		calls++
		failed, reached := fail(calls)
		if !failed {
			return commit(tx)
		}
		if reached {
			must(t, commit(tx))
		}
		return errors.New("sync failed")
	}
	t.Cleanup(func() { commitWatchJournal = commit })
}

// A save can fail after its commit reached the disk. The refusal must hold
// after a restart, without waiting for another request to clean up.
func TestRefusedWatchWriteIsNotReplayed(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	kept, refused := core.MovieKey(51), core.MovieKey(52)
	db := openWatchFile(t, dir)
	s := openWatchState(t, db, Options{})
	tx := holdWatchWriter(t, db)
	must(t, s.Progress(ctx, 1, kept, 10*time.Minute, time.Hour, "playing"))

	failWatchCommits(t, func(call int) (bool, bool) { return call == 1 || call == 2, true })
	if err := s.Scrobble(ctx, 1, refused); !errors.Is(err, errWatchNotDurable) || !errors.Is(err, errWatchUnconfirmed) {
		t.Fatalf("scrobble whose save cannot be undone: %v", err)
	}
	// This one replaces the first report, and its failed save removed it.
	failWatchCommits(t, func(call int) (bool, bool) { return call == 2, true })
	if err := s.Progress(ctx, 1, kept, 20*time.Minute, time.Hour, "playing"); !errors.Is(err, errWatchNotDurable) || errors.Is(err, errWatchUnconfirmed) {
		t.Fatalf("progress whose save was undone: %v", err)
	}
	if n := journalRows(t, s); n != 1 {
		t.Fatalf("journal rows right after the refusal = %d, want the one accepted write", n)
	}
	closeWithHeldWriter(t, s, tx)
	s = openWatchState(t, db, Options{})
	waitWatchIdle(t, s)
	requireWatch(t, s, 1, kept, 0, 10*time.Minute)
	requireWatch(t, s, 1, refused, 0, 0)
	requirePlays(t, db, refused, 0)
}

// A failed write must not take down, or make redundant, the reports that
// were saved with it.
func TestFailedWatchSaveLeavesOtherReportsAlone(t *testing.T) {
	db := openWatchFile(t, t.TempDir())
	s := openWatchState(t, db, Options{})
	p, key, other := s.pending, core.MovieKey(61), core.MovieKey(62)
	tx := holdWatchWriter(t, db)

	// The first save covers all three. The mark then fails alone. Beside it,
	// the progress report is dropped as a late beat; without it, it counts.
	failWatchCommits(t, func(call int) (bool, bool) { return call == 1 || call == 3, false })
	p.admit.Lock()
	type result struct {
		accepted bool
		err      error
	}
	results := make([]chan result, 3)
	writes := []struct {
		key core.RatingKey
		w   pendingWrite
	}{
		{key, pendingWrite{kind: watchScrobble}},
		{key, pendingWrite{kind: watchProgress, progress: progressWrite{offset: 25 * time.Minute, duration: time.Hour, state: "playing"}}},
		{other, pendingWrite{kind: watchScrobble}},
	}
	for i, write := range writes {
		results[i] = make(chan result, 1)
		go func() {
			ok, err := p.put(progressKey{1, write.key}, write.w)
			results[i] <- result{ok, err}
		}()
		for {
			p.mu.Lock()
			n := len(p.arriving)
			p.mu.Unlock()
			if n == i+1 {
				break
			}
			time.Sleep(time.Millisecond)
		}
	}
	p.admit.Unlock()
	if r := <-results[0]; r.accepted || !errors.Is(r.err, errWatchNotDurable) {
		t.Fatalf("failed mark = %+v", r)
	}
	for _, i := range []int{1, 2} {
		if r := <-results[i]; !r.accepted || r.err != nil {
			t.Fatalf("report %d = %+v, want accepted", i, r)
		}
	}
	must(t, tx.Rollback())
	waitWatchIdle(t, s)
	requireWatch(t, s, 1, key, 0, 25*time.Minute)
	requireWatch(t, s, 1, other, 1, 0)
}

// Marks that arrive together on one title all count: the expected number
// comes from the requests, not from what the queue made of them. The clock
// stands still, as it can within one tick.
func TestConcurrentMarksOnOneTitleAllCount(t *testing.T) {
	const marks = 40
	for _, held := range []bool{true, false} {
		t.Run(fmt.Sprint("held writer ", held), func(t *testing.T) {
			dir := t.TempDir()
			key := core.MovieKey(71)
			now := time.Now().UTC()
			opts := Options{Now: func() time.Time { return now }}
			db := openWatchFile(t, dir)
			s := openWatchState(t, db, opts)
			var tx *sql.Tx
			if held {
				tx = holdWatchWriter(t, db)
			}
			start := make(chan struct{})
			var wg sync.WaitGroup
			for range marks {
				wg.Go(func() {
					<-start
					if err := s.Scrobble(t.Context(), 1, key); err != nil {
						t.Error(err)
					}
				})
			}
			close(start)
			wg.Wait()
			if held {
				requireWatch(t, s, 1, key, marks, 0)
				closeWithHeldWriter(t, s, tx)
				if n := savedWatchRows(t, dir); n != marks {
					t.Fatalf("saved %d marks, want %d", n, marks)
				}
				s = openWatchState(t, db, opts)
			}
			waitWatchIdle(t, s)
			requireWatch(t, s, 1, key, marks, 0)
			requirePlays(t, db, key, marks)
		})
	}
}

// A mark can arrive in the clock tick of others that are saved and applied
// before its own save. It came last, so it must not look stale.
func TestLateSavedMarkIsNotStale(t *testing.T) {
	db := openWatchFile(t, t.TempDir())
	now := time.Now().UTC()
	s := openWatchState(t, db, Options{Now: func() time.Time { return now }})
	p, key := s.pending, core.MovieKey(72)
	until := func(what string, ok func() bool) {
		for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Millisecond) {
			p.mu.Lock()
			done := ok()
			p.mu.Unlock()
			if done {
				return
			}
			if time.Now().After(deadline) {
				t.Errorf("timed out waiting for %s", what)
				return
			}
		}
	}
	var wg sync.WaitGroup
	mark := func() {
		wg.Go(func() {
			if err := s.Scrobble(t.Context(), 1, key); err != nil {
				t.Error(err)
			}
		})
	}
	failWatchCommits(t, func(call int) (bool, bool) {
		if call == 1 { // saving the first two
			mark()
			until("the third mark", func() bool { return len(p.arriving) == 3 })
		}
		return false, false
	})
	p.admit.Lock()
	mark()
	mark()
	until("two marks", func() bool { return len(p.arriving) == 2 })
	p.admitArrivals()
	until("the first two to apply", func() bool { return len(p.entries) == 0 })
	p.admit.Unlock()
	wg.Wait()
	waitWatchIdle(t, s)
	requireWatch(t, s, 1, key, 3, 0)
	requirePlays(t, db, key, 3)
}

func TestUnreadableWatchJournalHoldsViewerChanges(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	key := core.MovieKey(81)
	db := openWatchFile(t, dir)
	s := openWatchState(t, db, Options{})
	tx := holdWatchWriter(t, db)
	must(t, s.Scrobble(ctx, 1, key))
	closeWithHeldWriter(t, s, tx)

	// Another connection owns the journal, so its content is unknown.
	path := filepath.Join(dir, "ether.db"+store.WatchJournalSuffix)
	owner, err := store.OpenSQLiteSidecar(path, watchJournalMaxBytes)
	must(t, err)
	defer owner.Close()
	if n := scanInt(t, owner, `SELECT COUNT(*) FROM accepted`); n != 1 {
		t.Fatalf("saved %d writes, want 1", n)
	}
	s = New(db, Options{PendingSQLite: true})
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	if _, err := s.FenceViewerWrites(ctx, 1, 0); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("fence without the journal: %v", err)
	}
	// A direct write would make the unread one look stale.
	if err := s.UnscrobbleMany(ctx, 1, []core.RatingKey{key}); !errors.Is(err, errWatchNotDurable) {
		t.Fatalf("direct write without the journal: %v", err)
	}
	must(t, owner.Close())
	release, err := s.FenceViewerWrites(ctx, 1, 0)
	must(t, err)
	requirePlays(t, db, key, 1)
	if n := journalRows(t, s); n != 0 {
		t.Fatalf("fenced viewer still has %d journal rows", n)
	}
	release(false)
}

func TestWatchDatabaseIDIsSyncedAfterAFailedAttempt(t *testing.T) {
	dir := t.TempDir()
	db := openWatchFile(t, dir)
	sync, calls := syncWatchCommits, 0
	t.Cleanup(func() { syncWatchCommits = sync })
	syncWatchCommits = func(file string) error {
		calls++
		if calls == 1 {
			return errors.New("sync failed")
		}
		return sync(file)
	}
	file := filepath.Join(dir, "ether.db")
	if _, err := watchDatabaseID(t.Context(), db, file); err == nil {
		t.Fatal("an ID that was not synced was returned")
	}
	if _, err := watchDatabaseID(t.Context(), db, file); err != nil || calls != 2 {
		t.Fatalf("second attempt: err=%v syncs=%d, want 2", err, calls)
	}
}

// Without HoldWatchReplay the worker starts on recovered writes at once.
func TestRecoveredWritesApplyWhileStateOpens(t *testing.T) {
	db := openWatchFile(t, t.TempDir())
	key := core.MovieKey(91)
	for round := range 15 {
		s := openWatchState(t, db, Options{})
		tx := holdWatchWriter(t, db)
		must(t, s.Scrobble(t.Context(), 1, key))
		closeWithHeldWriter(t, s, tx)
		s = openWatchState(t, db, Options{})
		waitWatchIdle(t, s)
		requirePlays(t, db, key, round+1)
		must(t, s.Close(t.Context()))
	}
}

// The queue forgets an item once its write is applied, but the item's time
// does not: the clock may stand still, or start an hour earlier.
func TestWatchWritesCountAfterEarlierOnesDrain(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	now := time.Now().UTC()
	opts := Options{Now: func() time.Time { return now }}
	db := openWatchFile(t, dir)
	s := openWatchState(t, db, opts)
	key := core.MovieKey(73)
	mark := func(want int) {
		t.Helper()
		must(t, s.Scrobble(ctx, 1, key))
		requireWatch(t, s, 1, key, want, 0) // before it is applied, too
		waitWatchIdle(t, s)
		requireWatch(t, s, 1, key, want, 0)
		requirePlays(t, db, key, want)
	}
	resume := func(views int, offset time.Duration) {
		t.Helper()
		watching := WithOrigin(ctx, Origin{Surface: "emby", SessionID: offset.String()})
		must(t, s.Progress(watching, 1, key, offset, time.Hour, "playing"))
		waitWatchIdle(t, s)
		requireWatch(t, s, 1, key, views, offset)
	}
	reopen := func() {
		t.Helper()
		must(t, s.Close(ctx))
		s = openWatchState(t, db, opts)
	}
	for n := range 3 {
		mark(n + 1)
	}
	resume(3, 20*time.Minute)
	resume(3, 25*time.Minute)
	reopen()
	resume(3, 30*time.Minute)
	now = now.Add(-time.Hour)
	reopen()
	mark(4)
	resume(4, 35*time.Minute)
	must(t, s.Unscrobble(ctx, 1, key))
	waitWatchIdle(t, s)
	requireWatch(t, s, 1, key, 0, 0)
	requirePlays(t, db, key, 4)
}

// An item's stored time can be under the title it was linked to.
func TestWatchWriteFollowsTheLinkedTitlesTime(t *testing.T) {
	ctx := t.Context()
	old, ok := core.AllocatedKey(core.KindMovie, 1)
	if !ok {
		t.Fatal("no allocated key")
	}
	linked := core.MovieKey(79)
	now := time.Now().UTC()
	db := openWatchFile(t, t.TempDir())
	s := openWatchState(t, db, Options{Now: func() time.Time { return now },
		ResolveTitleAlias: func(_ context.Context, _ *sql.Tx, key core.RatingKey) (core.RatingKey, error) {
			if key == old {
				return linked, nil
			}
			return key, nil
		}})
	must(t, s.Scrobble(ctx, 1, linked))
	waitWatchIdle(t, s)
	now = now.Add(-time.Minute)
	must(t, s.Scrobble(ctx, 1, old))
	waitWatchIdle(t, s)
	requirePlays(t, db, linked, 2)
	requireWatch(t, s, 1, linked, 2, 0)
}

// Marking a movie or a season goes straight to the database. It must wait
// its turn behind accepted writes, and not run while those are unknown.
func TestTreeMarksFollowAcceptedWrites(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	movie, episode := core.MovieKey(74), core.EpisodeKey(75, 1, 1)
	season := episode.Parent()
	db := openWatchFile(t, dir)
	s := openWatchState(t, db, Options{})
	tx := holdWatchWriter(t, db)
	must(t, s.Scrobble(ctx, 1, movie))
	must(t, s.Scrobble(ctx, 1, episode))
	closeWithHeldWriter(t, s, tx)

	owner, err := store.OpenSQLiteSidecar(filepath.Join(dir, "ether.db"+store.WatchJournalSuffix), watchJournalMaxBytes)
	must(t, err)
	defer owner.Close()
	if n := scanInt(t, owner, `SELECT COUNT(*) FROM accepted`); n != 2 {
		t.Fatalf("saved %d writes, want 2", n)
	}
	s = New(db, Options{PendingSQLite: true, HoldWatchReplay: true})
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	direct := map[string]func() error{
		"movie":  func() error { return s.ScrobbleTree(ctx, 1, movie, []core.RatingKey{movie}, false) },
		"season": func() error { return s.ScrobbleTree(ctx, 1, season, []core.RatingKey{episode}, false) },
		"clear":  func() error { return s.ClearWatchHistory(ctx, 1, nil) },
		"import": func() error {
			return s.ImportTransaction(ctx, func(*sql.Tx) (ImportBatch, error) { return ImportBatch{}, nil })
		},
	}
	for name, write := range direct {
		if err := write(); !errors.Is(err, errWatchNotDurable) {
			t.Fatalf("%s without the journal: %v", name, err)
		}
	}
	if n := scanInt(t, db, `SELECT COUNT(*) FROM state_watch`); n != 0 {
		t.Fatalf("refused writes left %d rows", n)
	}

	// Once the journal can be read, both marks count before the unmark.
	must(t, owner.Close())
	s.pending.mu.Lock()
	s.pending.journalNext = time.Time{}
	s.pending.mu.Unlock()
	for _, name := range []string{"movie", "season"} {
		must(t, direct[name]())
	}
	for _, key := range []core.RatingKey{movie, episode} {
		requirePlays(t, db, key, 1)
		requireWatch(t, s, 1, key, 0, 0)
	}
	if n := s.PendingWatchWrites(); n != 0 {
		t.Fatalf("%d writes still queued behind the direct ones", n)
	}

	// Nor can a write accepted before a clear come back after it.
	tx = holdWatchWriter(t, db)
	must(t, s.Scrobble(ctx, 1, movie))
	must(t, tx.Rollback())
	must(t, direct["clear"]())
	s.StartWatchReplay()
	waitWatchIdle(t, s)
	requireWatch(t, s, 1, movie, 0, 0)
	requirePlays(t, db, movie, 0)
}

// One damaged row says nothing about the others, or about whose they are.
func TestDamagedJournalRowKeepsItsSiblings(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	good, bad := core.MovieKey(76), core.MovieKey(77)
	db := openWatchFile(t, dir)
	s := openWatchState(t, db, Options{})
	tx := holdWatchWriter(t, db)
	must(t, s.Scrobble(ctx, 1, bad))
	must(t, s.Scrobble(ctx, 1, good))
	closeWithHeldWriter(t, s, tx)
	path := filepath.Join(dir, "ether.db"+store.WatchJournalSuffix)
	raw, err := store.OpenSQLiteSidecar(path, watchJournalMaxBytes)
	must(t, err)
	_, err = raw.ExecContext(ctx, `UPDATE accepted SET action='not an action' WHERE rating_key=?`, int64(bad))
	must(t, err)
	must(t, raw.Close())

	for range 2 { // the check changes nothing
		if err := CheckWatchJournal(ctx, db); !errors.Is(err, ErrWatchWritesPending) {
			t.Fatalf("check with a damaged row: %v", err)
		}
	}
	s = openWatchState(t, db, Options{})
	waitWatchIdle(t, s)
	requirePlays(t, db, good, 1)
	requirePlays(t, db, bad, 0)
	if n := scanInt(t, s.pending.journal.db, `SELECT COUNT(*) FROM unreadable`); n != 1 {
		t.Fatalf("kept %d damaged rows, want 1", n)
	}
	must(t, s.Close(ctx))
	must(t, CheckWatchJournal(ctx, db))
	if _, err := os.Stat(path + ".unusable"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the journal was set aside: %v", err)
	}

	// A damaged row counts as unwritten when it is the only one, too.
	raw, err = store.OpenSQLiteSidecar(path, watchJournalMaxBytes)
	must(t, err)
	_, err = raw.ExecContext(ctx, `INSERT INTO accepted(seq, user_id, rating_key, action) VALUES(1, 1, ?, x'00')`, int64(bad))
	must(t, err)
	must(t, raw.Close())
	if err := CheckWatchJournal(ctx, db); !errors.Is(err, ErrWatchWritesPending) {
		t.Fatalf("check with only a damaged row: %v", err)
	}

	// A journal this build cannot read may still be this database's.
	raw, err = store.OpenSQLiteSidecar(path, watchJournalMaxBytes)
	must(t, err)
	_, err = raw.ExecContext(ctx, `PRAGMA user_version=99`)
	must(t, err)
	must(t, raw.Close())
	if err := CheckWatchJournal(ctx, db); !errors.Is(err, errUnusableWatchJournal) {
		t.Fatalf("check of an unknown version: %v", err)
	}
}

// A start whose journal cannot be opened recovers by itself: nobody may ask
// for the title again. Recovered writes still wait for StartWatchReplay.
func TestWatchJournalRecoversWithoutARequest(t *testing.T) {
	db := openWatchFile(t, t.TempDir())
	key := core.MovieKey(78)
	s := openWatchState(t, db, Options{})
	tx := holdWatchWriter(t, db)
	must(t, s.Scrobble(t.Context(), 1, key))
	closeWithHeldWriter(t, s, tx)

	syncCommits := syncWatchCommits
	t.Cleanup(func() { syncWatchCommits = syncCommits })
	var calls atomic.Int32
	syncWatchCommits = func(file string) error {
		if calls.Add(1) == 1 {
			return errors.New("sync failed")
		}
		return syncCommits(file)
	}
	s = New(db, Options{PendingSQLite: true, HoldWatchReplay: true})
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	if err := s.pending.unavailable(); err == nil {
		t.Fatal("the journal opened without its database ID being synced")
	}
	for deadline := time.Now().Add(time.Minute); s.PendingWatchWrites() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the worker did not recover the journal")
		}
	}
	must(t, s.pending.unavailable())
	if _, _, ok := s.pending.next(); ok {
		t.Fatal("a recovered write was due before the replay was started")
	}
	requirePlays(t, db, key, 0)
	s.StartWatchReplay()
	waitWatchIdle(t, s)
	requirePlays(t, db, key, 1)
}

// A commit can succeed and still report an error, so the worker may run an
// action again in the same process.
func TestRetriedWatchActionCountsOnce(t *testing.T) {
	db := openWatchFile(t, t.TempDir())
	s := openWatchState(t, db, Options{})
	p, key := s.pending, core.MovieKey(41)
	p.mu.Lock()
	p.waiting = true
	p.mu.Unlock()
	must(t, s.Scrobble(t.Context(), 1, key))
	w := p.snapshot(1, []core.RatingKey{key})[key]
	must(t, p.apply(t.Context(), progressKey{1, key}, w))
	_, err := db.ExecContext(t.Context(), `DELETE FROM state_watch`)
	must(t, err)
	s.StartWatchReplay()
	waitWatchIdle(t, s)
	requirePlays(t, db, key, 1)
	if n := scanInt(t, db, `SELECT COUNT(*) FROM state_watch`); n != 0 {
		t.Fatalf("the retry wrote %d watch rows", n)
	}
}

func BenchmarkAcceptedScrobble(b *testing.B) {
	db, err := store.Open(b.Context(), b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	s := New(db, Options{PendingSQLite: true})
	defer s.Close(context.Background())
	for i := 0; b.Loop(); i++ {
		if err := s.Scrobble(b.Context(), 1, core.MovieKey(int64(i%500+1))); err != nil {
			b.Fatal(err)
		}
	}
}
