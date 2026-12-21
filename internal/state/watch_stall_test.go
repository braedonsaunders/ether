package state

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func setWatchSaveLimit(s *State, limit time.Duration) {
	s.pending.mu.Lock()
	defer s.pending.mu.Unlock()
	s.pending.saveLimit = limit
}

// stickWatchSave makes the next journal commit hang until release, and then
// succeed. started is closed once it hangs.
func stickWatchSave(t *testing.T) (started <-chan struct{}, release func()) {
	t.Helper()
	hung, free := make(chan struct{}), make(chan struct{})
	failWatchCommits(t, func(call int) (bool, bool) {
		if call == 1 {
			close(hung)
			<-free
		}
		return false, false
	})
	release = sync.OnceFunc(func() { close(free) })
	t.Cleanup(release)
	return hung, release
}

func waitSaved(t *testing.T, s *State) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Millisecond) {
		s.pending.mu.Lock()
		idle := len(s.pending.arriving) == 0 && !s.pending.leading
		s.pending.mu.Unlock()
		if idle {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the save did not finish")
		}
	}
}

func fromClient(ctx context.Context, id string) context.Context {
	return WithOrigin(ctx, Origin{Surface: "jellyfin", ClientID: id})
}

// The client is told a mark is not confirmed, its save lands later, and the
// client tries again: one play.
func TestStalledMarkCountsOnceAfterARetry(t *testing.T) {
	ctx := t.Context()
	db := openWatchFile(t, t.TempDir())
	s := openWatchState(t, db, Options{})
	setWatchSaveLimit(s, 100*time.Millisecond)
	key, other := core.MovieKey(101), core.MovieKey(102)
	_, release := stickWatchSave(t)
	tv := fromClient(ctx, "tv")

	if err := s.Scrobble(tv, 1, key); !errors.Is(err, ErrWatchSaveStalled) || !errors.Is(err, errWatchUnconfirmed) {
		t.Fatalf("mark whose save hangs: %v", err)
	}
	// Now the save is overdue. Nothing new is taken on, retries included.
	for name, write := range map[string]func() error{
		"retry":        func() error { return s.Scrobble(tv, 1, key) },
		"other viewer": func() error { return s.Scrobble(tv, 2, other) },
		"position":     func() error { return s.Progress(tv, 2, other, 9*time.Minute, time.Hour, "playing") },
		"direct write": func() error { return s.UnscrobbleMany(ctx, 1, []core.RatingKey{key}) },
	} {
		if err := write(); !errors.Is(err, ErrWatchSaveStalled) || errors.Is(err, errWatchUnconfirmed) {
			t.Fatalf("%s during the stall: %v, want a definite refusal", name, err)
		}
	}
	if h := s.WatchJournalHealth(); h == nil || h.State != "stalled" || !h.Refusing || h.Waiting != 1 {
		t.Fatalf("health during the stall: %+v", h)
	}
	requireWatch(t, s, 1, key, 0, 0)

	release()
	waitSaved(t, s)
	setWatchSaveLimit(s, time.Hour)
	requireWatch(t, s, 1, key, 0, 0) // taken back, as the client was told
	if n := journalRows(t, s); n != 0 {
		t.Fatalf("the abandoned mark left %d journal rows", n)
	}
	if h := s.WatchJournalHealth(); h.State != "ok" || h.Refusing {
		t.Fatalf("health after the stall: %+v", h)
	}
	must(t, s.Scrobble(tv, 1, key))
	waitWatchIdle(t, s)
	requireWatch(t, s, 1, key, 1, 0)
	requirePlays(t, db, key, 1)
	requirePlays(t, db, other, 0)
	// Answered marks repeat on purpose.
	must(t, s.Scrobble(tv, 1, key))
	waitWatchIdle(t, s)
	requirePlays(t, db, key, 2)
}

// A last position is kept even though its client gave up, and a completed
// viewing reported again is still one.
func TestStalledProgressIsKeptAndRepeatsHarmlessly(t *testing.T) {
	for _, tc := range []struct {
		name   string
		offset time.Duration
		plays  int
	}{{"position", 20 * time.Minute, 0}, {"completion", 58 * time.Minute, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithOrigin(t.Context(), Origin{Surface: "jellyfin", ClientID: "tv", SessionID: "one"})
			db := openWatchFile(t, t.TempDir())
			s := openWatchState(t, db, Options{})
			setWatchSaveLimit(s, 100*time.Millisecond)
			key := core.MovieKey(103)
			_, release := stickWatchSave(t)
			report := func() error { return s.Progress(ctx, 1, key, tc.offset, time.Hour, "stopped") }
			if err := report(); !errors.Is(err, errWatchUnconfirmed) {
				t.Fatalf("report whose save hangs: %v", err)
			}
			release()
			waitSaved(t, s)
			setWatchSaveLimit(s, time.Hour)
			offset := tc.offset
			if tc.plays != 0 {
				offset = 0
			}
			waitWatchIdle(t, s)
			requireWatch(t, s, 1, key, tc.plays, offset)
			must(t, report())
			waitWatchIdle(t, s)
			requireWatch(t, s, 1, key, tc.plays, offset)
			requirePlays(t, db, key, tc.plays)
		})
	}
}

// A report that never got its turn was not written, and is not later.
func TestReportBehindAStalledSaveIsWithdrawn(t *testing.T) {
	ctx := t.Context()
	db := openWatchFile(t, t.TempDir())
	s := openWatchState(t, db, Options{})
	setWatchSaveLimit(s, time.Hour)
	first, second := core.MovieKey(104), core.MovieKey(105)
	started, release := stickWatchSave(t)
	saved := make(chan error, 1)
	go func() { saved <- s.Scrobble(ctx, 1, first) }()
	<-started
	p := s.pending
	waiting := &admission{key: progressKey{2, second}, write: pendingWrite{kind: watchScrobble, progress: progressWrite{kind: watchScrobble, at: time.Now()}},
		done: make(chan struct{}), waiters: 1}
	p.mu.Lock()
	p.arriving = append(p.arriving, waiting)
	p.mu.Unlock()
	setWatchSaveLimit(s, time.Millisecond)
	_, _, err := p.await(waiting)
	setWatchSaveLimit(s, time.Hour)
	if !errors.Is(err, ErrWatchSaveStalled) || errors.Is(err, errWatchUnconfirmed) {
		t.Fatalf("report without a turn: %v, want a definite refusal", err)
	}
	release()
	must(t, <-saved)
	waitSaved(t, s)
	waitWatchIdle(t, s)
	requirePlays(t, db, first, 1)
	requirePlays(t, db, second, 0)
}

// A retry overtaking the first answer shares it. Two clients, or requests
// without an identity, are separate plays.
func TestRetryBeforeTheAnswerSharesIt(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second string
		plays         int
	}{{"same client", "tv", "tv", 1}, {"two clients", "tv", "phone", 2}, {"no identity", "", "", 2}} {
		t.Run(tc.name, func(t *testing.T) {
			db := openWatchFile(t, t.TempDir())
			s := openWatchState(t, db, Options{})
			setWatchSaveLimit(s, time.Hour)
			key := core.MovieKey(106)
			started, release := stickWatchSave(t)
			results := make(chan error, 2)
			mark := func(client string) { results <- s.Scrobble(fromClient(t.Context(), client), 1, key) }
			go mark(tc.first)
			<-started
			go mark(tc.second)
			for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Millisecond) {
				s.pending.mu.Lock()
				joined := len(s.pending.arriving) == 2 || s.pending.arriving[0].waiters == 2
				s.pending.mu.Unlock()
				if joined {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the second mark did not arrive")
				}
			}
			release()
			must(t, <-results)
			must(t, <-results)
			waitWatchIdle(t, s)
			requireWatch(t, s, 1, key, tc.plays, 0)
			requirePlays(t, db, key, tc.plays)
		})
	}
}

// The process dies after the save, before its answer. The client retries
// against the next start.
func TestRetryAcrossACrashCountsOnce(t *testing.T) {
	const dirEnv, modeEnv = "ETHER_TEST_WATCH_RETRY_DIR", "ETHER_TEST_WATCH_RETRY_MODE"
	key := core.MovieKey(107)
	if dir := os.Getenv(dirEnv); dir != "" {
		db := openWatchFile(t, dir)
		s := openWatchState(t, db, Options{})
		client := "tv"
		if os.Getenv(modeEnv) == "no identity" {
			client = ""
		}
		if os.Getenv(modeEnv) != "answered" {
			commit := commitWatchJournal
			commitWatchJournal = func(tx *sql.Tx) error {
				must(t, commit(tx))
				os.Exit(watchCrashCode)
				return nil
			}
		} else {
			holdWatchWriter(t, db) // the mark stays in the journal
		}
		must(t, s.Scrobble(fromClient(t.Context(), client), 1, key))
		for s.pending.unretired() != 0 { // until the answer is on record
			time.Sleep(time.Millisecond)
		}
		os.Exit(watchCrashCode)
	}
	for _, tc := range []struct {
		name, mode, client string
		plays              int
	}{
		{"retry", "", "tv", 1},
		{"other client", "", "phone", 2},
		{"no identity", "no identity", "", 2}, // cannot be told apart
		{"answered before", "answered", "tv", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			exe, err := os.Executable()
			must(t, err)
			cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestRetryAcrossACrashCountsOnce$")
			cmd.Env = append(os.Environ(), dirEnv+"="+dir, modeEnv+"="+tc.mode)
			if out, _ := cmd.CombinedOutput(); cmd.ProcessState.ExitCode() != watchCrashCode {
				t.Fatalf("child exit %d\n%s", cmd.ProcessState.ExitCode(), out)
			}
			db := openWatchFile(t, dir)
			s := openWatchState(t, db, Options{})
			ctx := fromClient(t.Context(), tc.client)
			must(t, s.Scrobble(ctx, 1, key))
			waitWatchIdle(t, s)
			requireWatch(t, s, 1, key, tc.plays, 0)
			requirePlays(t, db, key, tc.plays)
			// The doubt answers one retry. After that it is a new play.
			must(t, s.Scrobble(ctx, 1, key))
			waitWatchIdle(t, s)
			requirePlays(t, db, key, tc.plays+1)
		})
	}
}

// Stopping and removing a viewer keep their deadlines while the disk hangs.
// What was accepted before is there at the next start.
func TestStalledSaveKeepsDeadlines(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	db := openWatchFile(t, dir)
	s := openWatchState(t, db, Options{})
	kept, stuck := core.MovieKey(108), core.MovieKey(109)
	tx := holdWatchWriter(t, db)
	must(t, s.Scrobble(ctx, 1, kept))
	setWatchSaveLimit(s, 50*time.Millisecond)
	_, release := stickWatchSave(t)
	if err := s.Scrobble(fromClient(ctx, "tv"), 1, stuck); !errors.Is(err, errWatchUnconfirmed) {
		t.Fatalf("mark whose save hangs: %v", err)
	}
	returns := func(name string, call func(context.Context) error) {
		t.Helper()
		short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		result := make(chan error, 1)
		go func() { result <- call(short) }()
		select {
		case err := <-result:
			if err == nil {
				t.Fatalf("%s succeeded during the stall", name)
			}
		case <-time.After(time.Minute):
			t.Fatalf("%s ignored its deadline", name)
		}
	}
	returns("viewer change", func(ctx context.Context) error {
		_, err := s.FenceViewerWrites(ctx, 1, 0)
		return err
	})
	returns("drain", s.ClosePendingWatchWrites)
	returns("close", s.Close)
	release()
	waitSaved(t, s)
	must(t, tx.Rollback())
	<-s.pending.done
	s = openWatchState(t, db, Options{})
	waitWatchIdle(t, s)
	requirePlays(t, db, kept, 1)
	requirePlays(t, db, stuck, 0)
}

func TestWaitingReportsAreBounded(t *testing.T) {
	db := openWatchFile(t, t.TempDir())
	s := openWatchState(t, db, Options{})
	setWatchSaveLimit(s, time.Hour)
	started, release := stickWatchSave(t)
	saved := make(chan error, 1)
	go func() { saved <- s.Scrobble(t.Context(), 1, core.MovieKey(110)) }()
	<-started
	p := s.pending
	p.mu.Lock()
	for len(p.arriving) < watchArrivingMax {
		p.arriving = append(p.arriving, &admission{key: progressKey{2, core.MovieKey(111)}, done: make(chan struct{}), withdrawn: true})
	}
	p.mu.Unlock()
	if err := s.Scrobble(t.Context(), 1, core.MovieKey(112)); err == nil {
		t.Fatal("a report was queued past the bound")
	}
	release()
	must(t, <-saved)
	waitSaved(t, s)
	must(t, s.Scrobble(t.Context(), 1, core.MovieKey(112)))
}
