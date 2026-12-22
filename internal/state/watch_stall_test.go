package state

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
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
	late, cancel := context.WithTimeout(ctx, time.Millisecond)
	defer cancel()
	_, _, err := p.await(late, waiting)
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
		{"changed since", "", "tv", 2},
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
			if tc.name == "changed since" {
				must(t, s.UnscrobbleMany(ctx, 1, []core.RatingKey{key}))
				must(t, s.Scrobble(ctx, 1, key))
				waitWatchIdle(t, s)
				requireWatch(t, s, 1, key, 1, 0)
				requirePlays(t, db, key, tc.plays)
				return
			}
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

// arriveWhileHeld submits each step in turn while the first one's commit
// hangs, and returns their results in order once it is released.
func arriveWhileHeld(t *testing.T, s *State, started <-chan struct{}, release func(), steps ...func() error) {
	t.Helper()
	results := make([]chan error, len(steps))
	for i, step := range steps {
		results[i] = make(chan error, 1)
		go func() { results[i] <- step() }()
		if i == 0 {
			<-started
			continue
		}
		for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Millisecond) {
			s.pending.mu.Lock()
			arrived := s.pending.awaiting == i+1
			s.pending.mu.Unlock()
			if arrived {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("step %d did not arrive", i)
			}
		}
	}
	release()
	for i := range results {
		if err := <-results[i]; err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
}

// The newest choice wins, even when it looks like a retry of an older one
// whose save still hangs.
func TestHeldSaveKeepsTheLatestChoice(t *testing.T) {
	for _, tc := range []struct {
		name         string
		steps        string // w: watched, u: unwatched, p: new playback, l: late beat, o: watched on another client
		views, plays int
		offset       time.Duration
	}{
		{"watched unwatched watched", "wuw", 1, 2, 0},
		{"unwatched watched unwatched", "uwu", 0, 1, 0},
		{"retry of the latest", "wuww", 1, 2, 0},
		{"watched playing watched", "wpw", 2, 2, 0},
		{"retry after a late beat", "wlw", 1, 1, 0},
		{"retry around another client", "wow", 2, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openWatchFile(t, t.TempDir())
			s := openWatchState(t, db, Options{})
			setWatchSaveLimit(s, time.Hour)
			key := core.MovieKey(120)
			tv := WithOrigin(t.Context(), Origin{Surface: "jellyfin", ClientID: "tv", SessionID: "one"})
			next := WithOrigin(t.Context(), Origin{Surface: "jellyfin", ClientID: "tv", SessionID: "two"})
			var steps []func() error
			for _, step := range tc.steps {
				steps = append(steps, func() error {
					switch step {
					case 'w':
						return s.Scrobble(tv, 1, key)
					case 'u':
						return s.Unscrobble(tv, 1, key)
					case 'o':
						return s.Scrobble(fromClient(t.Context(), "phone"), 1, key)
					case 'p':
						return s.Progress(next, 1, key, 20*time.Minute, time.Hour, "playing")
					default:
						return s.Progress(tv, 1, key, 20*time.Minute, time.Hour, "playing")
					}
				})
			}
			started, release := stickWatchSave(t)
			arriveWhileHeld(t, s, started, release, steps...)
			waitWatchIdle(t, s)
			requireWatch(t, s, 1, key, tc.views, tc.offset)
			requirePlays(t, db, key, tc.plays)
		})
	}
}

// Retries sharing one hung save are bounded with everything else, and none
// may start a new wait on a write that is already late.
func TestSharedWaitsAreBounded(t *testing.T) {
	db := openWatchFile(t, t.TempDir())
	s := openWatchState(t, db, Options{})
	setWatchSaveLimit(s, time.Hour)
	key, tv := core.MovieKey(121), fromClient(t.Context(), "tv")
	started, release := stickWatchSave(t)
	const extra = 40
	results := make(chan error, watchArrivingMax+extra)
	mark := func() { results <- s.Scrobble(tv, 1, key) }
	go mark()
	<-started
	for range watchArrivingMax + extra - 1 {
		go mark()
	}
	for range extra { // everyone else keeps waiting
		if err := <-results; err == nil {
			t.Fatal("a retry was answered while the save hung")
		}
	}
	p := s.pending
	var awaiting, arriving, waiters int
	for deadline := time.Now().Add(time.Minute); waiters != watchArrivingMax && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		p.mu.Lock()
		awaiting, arriving, waiters = p.awaiting, len(p.arriving), p.arriving[0].waiters
		p.mu.Unlock()
	}
	if awaiting != watchArrivingMax || arriving != 1 || waiters != watchArrivingMax {
		t.Fatalf("waiting %d on %d writes, %d on the first; want %d on 1", awaiting, arriving, waiters, watchArrivingMax)
	}

	// Late now, though earlier callers still wait on it. The disk operation
	// itself is not overdue, and there is room for one more.
	p.mu.Lock()
	p.arriving[0].arrived = time.Now().Add(-2 * time.Hour)
	p.awaiting -= extra
	p.mu.Unlock()
	if err := s.Scrobble(tv, 1, key); !errors.Is(err, ErrWatchSaveStalled) {
		t.Fatalf("retry on a late write: %v", err)
	}
	p.mu.Lock()
	joined := p.arriving[0].waiters != waiters
	p.awaiting += extra
	p.mu.Unlock()
	if joined {
		t.Fatal("a retry joined a late write")
	}
	release()
	for range watchArrivingMax {
		must(t, <-results)
	}
	waitWatchIdle(t, s)
	requirePlays(t, db, key, 1)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.awaiting != 0 {
		t.Fatalf("%d waits were not released", p.awaiting)
	}
}

// waitOnQueueLock waits until a goroutine in fn is blocked on a mutex.
func waitOnQueueLock(t *testing.T, fn string) {
	t.Helper()
	buf := make([]byte, 16<<20)
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Millisecond) {
		for _, stack := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
			if strings.Contains(stack, fn) && strings.Contains(stack, "sync.(*Mutex).Lock") {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never waited for the lock", fn)
		}
	}
}

func countStacks(t *testing.T, fn string) int {
	t.Helper()
	buf := make([]byte, 16<<20)
	return strings.Count(string(buf[:runtime.Stack(buf, true)]), fn)
}

// Every viewer change waits for the journal to forget the viewer. While that
// hangs, each one times out, and none leaves work behind.
func TestTimedOutFencesShareOneRetirement(t *testing.T) {
	ctx := t.Context()
	db := openWatchFile(t, t.TempDir())
	s := openWatchState(t, db, Options{})
	syncCommits := syncWatchCommits
	hung, free := make(chan struct{}), make(chan struct{})
	hang, release := sync.OnceFunc(func() { close(hung) }), sync.OnceFunc(func() { close(free) })
	syncWatchCommits = func(file string) error {
		hang()
		<-free
		return syncCommits(file)
	}
	t.Cleanup(func() {
		release()
		s.pending.retiring.Lock()
		defer s.pending.retiring.Unlock()
		syncWatchCommits = syncCommits
	})
	key := core.MovieKey(122)
	must(t, s.Scrobble(ctx, 1, key))
	waitWatchIdle(t, s)
	fence := func(limit time.Duration) (func(bool), error) {
		short, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		return s.FenceViewerWrites(short, 1, 0)
	}
	for i := range 60 {
		if _, err := fence(5 * time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("fence %d while the journal hangs: %v", i, err)
		}
	}
	<-hung
	// The shared run, and the worker's own.
	if n := countStacks(t, "(*pendingWrites).retireApplied("); n < 1 || n > 2 {
		t.Fatalf("%d retirements are running after 60 timed-out fences, want at most 2", n)
	}
	release()
	unfence, err := fence(time.Minute)
	must(t, err)
	if n := journalRows(t, s); n != 0 {
		t.Fatalf("the fence returned with %d journal rows left", n)
	}
	unfence(false)
	must(t, s.Scrobble(ctx, 1, key))
}

// The mark can be applied between its save and the late beat's turn. The
// beat still trails that mark, and must not reopen the title.
func TestLateBeatDoesNotReopenAnAppliedMark(t *testing.T) {
	db := openWatchFile(t, t.TempDir())
	s := openWatchState(t, db, Options{})
	setWatchSaveLimit(s, time.Hour)
	p, key := s.pending, core.MovieKey(123)
	tv := WithOrigin(t.Context(), Origin{Surface: "jellyfin", ClientID: "tv", SessionID: "one"})
	results := make(chan error, 3)
	arrive := func(n int, write func() error) {
		go func() { results <- write() }()
		for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Millisecond) {
			p.mu.Lock()
			arrived := p.awaiting == n
			p.mu.Unlock()
			if arrived {
				return
			}
			if time.Now().After(deadline) {
				t.Errorf("write %d did not arrive", n)
				return
			}
		}
	}
	failWatchCommits(t, func(call int) (bool, bool) {
		if call == 1 { // saving the mark
			arrive(2, func() error { return s.Progress(tv, 1, key, 20*time.Minute, time.Hour, "playing") })
			arrive(3, func() error { return s.Scrobble(tv, 1, key) }) // its retry
		}
		return false, false
	})
	p.admit.Lock()
	arrive(1, func() error { return s.Scrobble(tv, 1, key) })
	p.admitArrivals()
	waitWatchIdle(t, s) // the mark is applied, and the beat has yet to be admitted
	requirePlays(t, db, key, 1)
	p.admit.Unlock()
	for range 3 {
		must(t, <-results)
	}
	waitSaved(t, s)
	waitWatchIdle(t, s)
	requireWatch(t, s, 1, key, 1, 0)
	requirePlays(t, db, key, 1)
}

// blockedRead is a doubt's read that hangs until release, ignoring its
// context as a hung disk does.
type blockedRead struct {
	calls   atomic.Int32
	release func()
}

func blockDoubtReads(t *testing.T, s *State) *blockedRead {
	t.Helper()
	free := make(chan struct{})
	b := &blockedRead{release: sync.OnceFunc(func() { close(free) })}
	t.Cleanup(b.release)
	s.pending.mu.Lock()
	defer s.pending.mu.Unlock()
	s.pending.readStored = func(_ context.Context, user int64, key core.RatingKey) (core.WatchStatus, error) {
		b.calls.Add(1)
		<-free
		return s.Get(context.Background(), user, key)
	}
	return b
}

// recoveredMark leaves key watched, with the mark in doubt as it is after a
// crash before its answer.
func recoveredMark(t *testing.T, s *State, ctx context.Context, key core.RatingKey) {
	t.Helper()
	must(t, s.Scrobble(ctx, 1, key))
	waitWatchIdle(t, s)
	s.pending.mu.Lock()
	defer s.pending.mu.Unlock()
	s.pending.addDoubtLocked(progressKey{1, key}, progressWrite{kind: watchScrobble, origin: originFrom(ctx), at: time.Now()})
}

func waitAwaiting(t *testing.T, s *State, n int) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Millisecond) {
		s.pending.mu.Lock()
		awaiting := s.pending.awaiting
		s.pending.mu.Unlock()
		if awaiting == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d requests waiting, want %d", awaiting, n)
		}
	}
}

// Retries of a recovered mark first read the item. While that read hangs
// they take places in the same bound, and share one read.
func TestRecoveredRetriesAreBoundedWhileTheReadHangs(t *testing.T) {
	db := openWatchFile(t, t.TempDir())
	s := openWatchState(t, db, Options{})
	setWatchSaveLimit(s, time.Hour)
	key, tv := core.MovieKey(124), fromClient(t.Context(), "tv")
	recoveredMark(t, s, tv, key)
	blocked := blockDoubtReads(t, s)
	const extra = 40
	results := make(chan error, watchArrivingMax+extra)
	for range watchArrivingMax + extra {
		go func() { results <- s.Scrobble(tv, 1, key) }()
	}
	for range extra {
		if err := <-results; err == nil {
			t.Fatal("a retry was answered while its read hung")
		}
	}
	waitAwaiting(t, s, watchArrivingMax)
	if n := blocked.calls.Load(); n != 1 {
		t.Fatalf("%d reads for one item, want 1", n)
	}
	if err := s.Scrobble(tv, 2, core.MovieKey(125)); err == nil {
		t.Fatal("a report was taken past the bound")
	}
	// They were all retries of the one mark.
	blocked.release()
	for range watchArrivingMax {
		must(t, <-results)
	}
	waitAwaiting(t, s, 0)
	waitWatchIdle(t, s)
	requireWatch(t, s, 1, key, 1, 0)
	requirePlays(t, db, key, 1)
}

// The read and the save share the request's one deadline, and a read that
// ignores its deadline holds one goroutine.
func TestRecoveredRetryHasOneDeadline(t *testing.T) {
	db := openWatchFile(t, t.TempDir())
	s := openWatchState(t, db, Options{})
	key, tv := core.MovieKey(126), fromClient(t.Context(), "tv")
	recoveredMark(t, s, tv, key)
	blocked := blockDoubtReads(t, s)
	setWatchSaveLimit(s, 20*time.Millisecond)
	for range 30 {
		if err := s.Scrobble(tv, 1, key); !errors.Is(err, ErrWatchSaveStalled) || errors.Is(err, errWatchUnconfirmed) {
			t.Fatalf("retry whose read hangs: %v, want a definite refusal", err)
		}
	}
	if n := blocked.calls.Load(); n != 1 {
		t.Fatalf("%d reads are hanging, want 1", n)
	}
	waitAwaiting(t, s, 0)

	// The item changed, so the mark is new and goes on to a save, which
	// hangs. By then the limit for new requests is an hour, but this one
	// keeps the deadline it arrived with.
	setWatchSaveLimit(s, time.Hour)
	blocked.release()
	must(t, s.UnscrobbleMany(tv, 1, []core.RatingKey{key}))
	p := s.pending
	p.mu.Lock()
	p.saveLimit = 500 * time.Millisecond
	p.readStored = func(ctx context.Context, user int64, key core.RatingKey) (core.WatchStatus, error) {
		setWatchSaveLimit(s, time.Hour)
		return s.Get(ctx, user, key)
	}
	p.mu.Unlock()
	started, release := stickWatchSave(t)
	result := make(chan error, 1)
	go func() { result <- s.Scrobble(tv, 1, key) }()
	<-started
	select {
	case err := <-result:
		if !errors.Is(err, errWatchUnconfirmed) {
			t.Fatalf("mark whose save hangs after its read: %v", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("the save got a deadline of its own")
	}
	release()
	waitSaved(t, s)
	must(t, s.Scrobble(tv, 1, key))
	waitWatchIdle(t, s)
	requireWatch(t, s, 1, key, 1, 0)
	requirePlays(t, db, key, 2)
}

// A change made while a shared read runs may be missing from it.
func TestRecoveredRetryDoesNotTrustAnOlderRead(t *testing.T) {
	db := openWatchFile(t, t.TempDir())
	s := openWatchState(t, db, Options{})
	setWatchSaveLimit(s, time.Hour)
	key, tv := core.MovieKey(127), fromClient(t.Context(), "tv")
	recoveredMark(t, s, tv, key)
	stale, err := s.Get(tv, 1, key)
	must(t, err)
	reading, free := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	p := s.pending
	p.mu.Lock()
	p.readStored = func(ctx context.Context, user int64, key core.RatingKey) (core.WatchStatus, error) {
		if calls.Add(1) == 1 {
			close(reading)
			<-free
			return stale, nil
		}
		return s.Get(ctx, user, key)
	}
	p.mu.Unlock()
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- s.Scrobble(fromClient(t.Context(), "tv"), 1, key) }()
	<-reading
	must(t, s.UnscrobbleMany(tv, 1, []core.RatingKey{key}))
	go func() { second <- s.Scrobble(tv, 1, key) }()
	waitAwaiting(t, s, 2)
	close(free)
	must(t, <-first)
	must(t, <-second)
	waitWatchIdle(t, s)
	requireWatch(t, s, 1, key, 1, 0)
	requirePlays(t, db, key, 2)
}

// A crash can leave many titles in doubt. Retries for all of them must not
// each leave a read on a hung disk.
func TestDoubtfulTitlesShareOneReadSlot(t *testing.T) {
	const titles = 50
	ctx := t.Context()
	db := openWatchFile(t, t.TempDir())
	s := openWatchState(t, db, Options{})
	tv := fromClient(ctx, "tv")
	key := func(i int) core.RatingKey { return core.MovieKey(int64(200 + i)) }
	for i := range titles {
		recoveredMark(t, s, tv, key(i))
	}
	blocked := blockDoubtReads(t, s)
	setWatchSaveLimit(s, 5*time.Millisecond)
	for range 2 {
		for i := range titles {
			if err := s.Scrobble(tv, 1, key(i)); !errors.Is(err, ErrWatchSaveStalled) || errors.Is(err, errWatchUnconfirmed) {
				t.Fatalf("retry for title %d: %v, want a definite refusal", i, err)
			}
		}
	}
	if n := blocked.calls.Load(); n != 1 {
		t.Fatalf("%d reads started on the hung disk, want 1", n)
	}
	if n := countStacks(t, "(*blockedRead)") + countStacks(t, "blockDoubtReads.func"); n < 1 {
		t.Fatal("the hung read is not running")
	}

	// Every doubt survives the stall and still answers its retry.
	setWatchSaveLimit(s, time.Hour)
	blocked.release()
	results := make(chan error, titles)
	for i := range titles {
		go func() { results <- s.Scrobble(tv, 1, key(i)) }()
	}
	for range titles {
		must(t, <-results)
	}
	waitWatchIdle(t, s)
	for i := range titles {
		requirePlays(t, db, key(i), 1)
	}
}

// A request whose time is up starts no disk work: not a shared job, and not
// a save.
func TestExpiredRequestStartsNoDiskWork(t *testing.T) {
	db := openWatchFile(t, t.TempDir())
	// Admitting a report is what gives it a time.
	var admitted atomic.Int32
	s := openWatchState(t, db, Options{Now: func() time.Time { admitted.Add(1); return time.Now() }})
	p := s.pending
	expired, cancel := context.WithCancel(t.Context())
	cancel()
	var slot *diskJob
	for range 50 {
		if err := p.joinJob(expired, &slot, func() error { t.Error("an expired caller started a job"); return nil }); !errors.Is(err, context.Canceled) {
			t.Fatalf("join after the deadline: %v", err)
		}
	}
	p.mu.Lock()
	if slot != nil {
		t.Error("an expired caller left a job behind")
	}
	p.mu.Unlock()

	var commits atomic.Int32
	failWatchCommits(t, func(int) (bool, bool) { commits.Add(1); return false, false })
	key := core.MovieKey(130)
	setWatchSaveLimit(s, time.Nanosecond)
	admitted.Store(0)
	for range 50 {
		if err := s.Scrobble(t.Context(), 1, key); !errors.Is(err, ErrWatchSaveStalled) || errors.Is(err, errWatchUnconfirmed) {
			t.Fatalf("mark without time left: %v, want a definite refusal", err)
		}
	}
	if n := admitted.Load(); n != 0 {
		t.Fatalf("%d expired requests were admitted", n)
	}
	waitSaved(t, s)
	if n := commits.Load(); n != 0 {
		t.Fatalf("%d saves started for expired requests", n)
	}
	setWatchSaveLimit(s, time.Hour)
	must(t, s.Scrobble(t.Context(), 1, key))
	waitWatchIdle(t, s)
	requirePlays(t, db, key, 1)
}

// The deadline can pass while a request waits for the queue's lock. It was
// in time when it began to wait, and is not once it has the lock.
func TestDeadlinePassingAtTheQueueLockStartsNothing(t *testing.T) {
	db := openWatchFile(t, t.TempDir())
	s := openWatchState(t, db, Options{})
	p := s.pending
	key := core.MovieKey(131)
	for name, tc := range map[string]struct {
		fn   string
		call func(ctx context.Context) error
	}{
		"shared read": {"(*pendingWrites).joinJob(", func(ctx context.Context) error {
			var slot *diskJob
			err := p.joinJob(ctx, &slot, func() error { t.Error("an expired caller started a job"); return nil })
			if slot != nil {
				t.Error("an expired caller left a job behind")
			}
			return err
		}},
		"save": {"(*pendingWrites).admitRequest(", func(ctx context.Context) error {
			a, err := p.admitRequest(ctx, progressKey{1, key}, pendingWrite{kind: watchScrobble, progress: progressWrite{kind: watchScrobble}})
			if a != nil {
				t.Error("an expired request was admitted")
			}
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, expire := context.WithCancel(t.Context())
			defer expire()
			result := make(chan error, 1)
			p.mu.Lock()
			go func() { result <- tc.call(ctx) }()
			waitOnQueueLock(t, tc.fn)
			expire()
			p.mu.Unlock()
			if err := <-result; err == nil {
				t.Fatal("the request went on after its deadline")
			}
		})
	}
	waitSaved(t, s)
	waitWatchIdle(t, s)
	requirePlays(t, db, key, 0)
	must(t, s.Scrobble(t.Context(), 1, key))
	waitWatchIdle(t, s)
	requirePlays(t, db, key, 1)
}
