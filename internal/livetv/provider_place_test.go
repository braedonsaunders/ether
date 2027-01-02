package livetv

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// placedStream is a stream on the only connection of a source with counted logins.
func placedStream(t *testing.T, s *Service) (l *loginLease, cut context.Context) {
	t.Helper()
	src := Source{ID: "pool", LoginPool: true, Auth: &SourceAuth{Type: "xtream", Server: "https://panel.example", Username: "one", Password: "secret"},
		Account: &ProviderAccount{Status: "Active", MaxConnections: 1}}
	s.setSourceEntry(src.ID, authEntry{pool: &src, at: time.Now()})
	l, err := s.leaseLogin(t.Context(), src.ID, "https://panel.example/live/one/secret/1.ts", http.Header{})
	if err != nil {
		t.Fatal(err)
	}
	cut, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.loginPool.mu.Lock()
	l.grants[&inputGrant{cancel: cancel}] = struct{}{}
	s.loginPool.mu.Unlock()
	return l, cut
}

func TestLiveStreamOutlivesABusyDatabase(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) != "" {
		t.Skip("synctest bubbles cannot own PostgreSQL connections; TestLoginPlaceRenewal asks PostgreSQL")
	}
	for _, tc := range []struct {
		name   string
		held   time.Duration
		others bool // another server could use the connection
		kept   bool // and has promised its place
		taken  bool // another holder has the place afterwards
		lives  bool
		failed int // a run of failed renewals is told once
	}{
		{name: "six seconds", held: 16 * time.Second, lives: true},   // the first renewal is due after ten
		{name: "forty seconds", held: 40 * time.Second, lives: true}, // a write waits as long as the place counts
		{name: "until the place has run out", held: 46 * time.Second, others: true, failed: 1},
		{name: "an hour in which other servers promise the place", held: time.Hour, others: true, kept: true, lives: true, failed: 1},
		{name: "an hour on a server that is alone", held: time.Hour, lives: true, failed: 1},
		{name: "somebody else has the place", held: time.Second, taken: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := store.OpenMemory(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			synctest.Test(t, func(t *testing.T) {
				var log lockedBuffer
				s := testService(t, Options{DB: db, Logger: slog.New(slog.NewTextHandler(&log, nil)), Now: time.Now, Alone: func() bool { return !tc.others }})
				defer func() {
					s.Close()
					synctest.Wait()
				}()
				l, cut := placedStream(t, s)
				conn, err := db.Conn(context.Background()) // the only one there is
				if err != nil {
					t.Fatal(err)
				}
				for end := time.Now().Add(tc.held); time.Now().Before(end); time.Sleep(min(5*time.Second, time.Until(end))) {
					if tc.kept {
						s.PlacesPromised(time.Now(), s.HeldPlaces())
					}
				}
				if tc.taken {
					if _, err := conn.ExecContext(context.Background(), `UPDATE livetv_login_slots SET holder='another node'`); err != nil {
						t.Fatal(err)
					}
				}
				conn.Close()
				time.Sleep(2 * time.Minute)
				synctest.Wait()
				if lives := cut.Err() == nil && !l.lost.Load(); lives != tc.lives {
					t.Errorf("the stream lives: %v, want %v\n%s", lives, tc.lives, log.String())
				}
				failed := strings.Count(log.String(), "could not be renewed")
				lost := strings.Count(log.String(), "its provider connection was lost")
				if failed != tc.failed || (lost == 1) == tc.lives {
					t.Errorf("log tells %d failed renewals and %d ends:\n%s", failed, lost, log.String())
				}
			})
		})
	}
}

// renewed writes the lease's place anew and tells whether it is still its own.
func renewed(t *testing.T, s *Service, l *loginLease) bool {
	t.Helper()
	held, err := s.extendPlaces(t.Context(), s.o.DB, []string{l.holder}, LoginPlaceFor)
	if err != nil {
		t.Fatal(err)
	}
	return len(held) == 1
}

// The place itself, on either database: it goes on for its holder while nobody
// else has it, and never gets shorter.
func TestLoginPlaceRenewal(t *testing.T) {
	s := testService(t, Options{})
	l, _ := placedStream(t, s)
	later := time.Now().Add(time.Hour).UnixMilli()
	if _, err := s.o.DB.ExecContext(t.Context(), `UPDATE livetv_login_slots SET until_ms=?`, later); err != nil {
		t.Fatal(err)
	}
	if !renewed(t, s, l) || savedPlace(t, s.o.DB, l.holder).UnixMilli() != later {
		t.Fatal("a renewal shortened the place")
	}
	// It ran out while the database was away, and nobody took it.
	if _, err := s.o.DB.ExecContext(t.Context(), `UPDATE livetv_login_slots SET until_ms=1`); err != nil {
		t.Fatal(err)
	}
	if !renewed(t, s, l) || time.Until(savedPlace(t, s.o.DB, l.holder)) <= 0 {
		t.Fatal("lost a place that nobody took")
	}
	// It ran out again, and a second stream comes first.
	if _, err := s.o.DB.ExecContext(t.Context(), `UPDATE livetv_login_slots SET until_ms=1`); err != nil {
		t.Fatal(err)
	}
	s.loginPool.mu.Lock()
	l.ends = time.Now()
	s.loginPool.mu.Unlock()
	if other, err := s.leaseLogin(t.Context(), l.source, "https://panel.example/live/one/secret/2.ts", http.Header{}); !errors.Is(err, ErrProviderBusy) {
		t.Fatalf("the only connection was given to a second stream: %v, %v", other, err)
	}
	if _, err := s.o.DB.ExecContext(t.Context(), `UPDATE livetv_login_slots SET holder='another node'`); err != nil {
		t.Fatal(err)
	}
	if renewed(t, s, l) {
		t.Fatal("renewed a place that somebody else has")
	}
}

// A place that runs out right before a second stream's claim counts still, and
// the holder knows it only once that is saved.
func TestLoginPlaceRunsOutBeforeAClaim(t *testing.T) {
	s := testService(t, Options{})
	l, _ := placedStream(t, s)
	if _, err := s.o.DB.ExecContext(t.Context(), `UPDATE livetv_login_slots SET until_ms=1`); err != nil {
		t.Fatal(err)
	}
	until := func() time.Time {
		s.loginPool.mu.Lock()
		defer s.loginPool.mu.Unlock()
		return l.ends
	}
	s.loginPool.mu.Lock()
	l.ends = time.Now()
	s.loginPool.mu.Unlock()
	before := until()
	tx, err := s.o.DB.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.renewRunOut(t.Context(), tx, l.source, l.login, time.Now()); err != nil {
		t.Fatal(err)
	}
	tx.Rollback()
	if !until().Equal(before) {
		t.Error("the holder counts on a place that wasn't saved")
	}
	if slot, _, _, err := s.claimLoginSlot(t.Context(), l.source, l.login, "second", nil, 1, 0, LoginPlaceFor); err != nil || slot >= 0 {
		t.Fatalf("the only connection went to a second stream: %d, %v", slot, err)
	}
	if !until().After(before) {
		t.Error("the holder doesn't know that its place counts again")
	}
	var holder string
	var saved int64
	if err := s.o.DB.QueryRowContext(t.Context(), `SELECT holder, until_ms FROM livetv_login_slots`).Scan(&holder, &saved); err != nil || holder != l.holder || saved <= time.Now().UnixMilli() {
		t.Fatalf("the place: %q until %d, %v", holder, saved, err)
	}
}

// One server is cut off from the database while another serves new viewers: they
// never have the same counted connection at once.
func TestTwoServersNeverShareAPlace(t *testing.T) {
	one := testService(t, Options{Alone: func() bool { return false }})
	l, _ := placedStream(t, one)
	two := testService(t, Options{DB: one.o.DB})
	src := Source{ID: l.source, LoginPool: true, Auth: &SourceAuth{Type: "xtream", Server: "https://panel.example", Username: "one", Password: "secret"},
		Account: &ProviderAccount{Status: "Active", MaxConnections: 1}}
	two.setSourceEntry(src.ID, authEntry{pool: &src, at: time.Now()})
	open := func() error {
		_, err := two.leaseLogin(t.Context(), src.ID, "https://panel.example/live/one/secret/2.ts", http.Header{})
		return err
	}
	if err := open(); !errors.Is(err, ErrProviderBusy) {
		t.Fatalf("the place of the cut-off server: %v", err)
	}
	var saved int64
	if err := one.o.DB.QueryRowContext(t.Context(), `SELECT until_ms FROM livetv_login_slots`).Scan(&saved); err != nil {
		t.Fatal(err)
	}
	if until := l.guard.Load().until.UnixMilli(); until > saved {
		t.Fatalf("the cut-off server goes on until %d, its place counts until %d", until, saved)
	}
	if _, err := one.o.DB.ExecContext(t.Context(), `UPDATE livetv_login_slots SET until_ms=1`); err != nil {
		t.Fatal(err)
	}
	if err := open(); err != nil {
		t.Fatalf("the place has run out: %v", err)
	}
	if renewed(t, one, l) {
		t.Fatal("back again, the first server takes the place from the second")
	}
}

func TestTransferableLoginFencesBeforeReuse(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) != "" {
		t.Skip("virtual clock uses the in-memory database")
	}
	db := store.OpenTest(t)
	synctest.Test(t, func(t *testing.T) {
		s := testService(t, Options{DB: db, Node: "worker", Alone: func() bool { return false }})
		defer s.Close()
		l, cut := placedStream(t, s)
		synctest.Wait()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		conn, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		var until int64
		if err := conn.QueryRowContext(t.Context(), "SELECT until_ms FROM livetv_login_slots WHERE holder=?", l.holder).Scan(&until); err != nil {
			t.Fatal(err)
		}
		if remaining := time.Until(time.UnixMilli(until)); remaining != 6*time.Second {
			t.Errorf("remaining hold = %v after 2s, want 6s", remaining)
		}
		time.Sleep(3500 * time.Millisecond)
		if cut.Err() != nil {
			t.Fatal("fenced while still within the renewal window")
		}
		time.Sleep(1200 * time.Millisecond)
		synctest.Wait()
		if cut.Err() == nil || !l.lost.Load() {
			t.Error("provider still connected after four seconds without renewal")
		}
	})
}

func TestViewerLoginPeerCoversDatabasePause(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) != "" {
		t.Skip("virtual clock uses the in-memory database")
	}
	db := store.OpenTest(t)
	synctest.Test(t, func(t *testing.T) {
		var answered int
		s := testService(t, Options{DB: db, Node: "worker", Alone: func() bool { return false }, AskRenewal: func(_ context.Context, holders []string, span time.Duration) ([]string, time.Duration) {
			answered++
			return holders, span
		}})
		defer s.Close()
		l, cut := placedStream(t, s)
		synctest.Wait()
		conn, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Second)
		conn.Close()
		synctest.Wait()
		if answered == 0 || !l.mayRead() || cut.Err() != nil {
			t.Fatal("healthy peer could not protect a viewer through a ten second database pause")
		}
	})
}

// pastGuard puts the lease as a process finds it that was frozen: its timer has
// not run yet, and its guard has passed.
func pastGuard(l *loginLease) {
	l.guard.Store(&lineGuard{time.Now().Add(-6 * time.Second)})
}

func TestThawedViewerChecksHolderBeforeReading(t *testing.T) {
	s := testService(t, Options{Node: "worker", Alone: func() bool { return false }})
	l, cut := placedStream(t, s)
	// Simulate the process waking after ten seconds. The read wins the
	// scheduling race with the renewal ticker.
	pastGuard(l)
	if _, err := s.o.DB.ExecContext(t.Context(), "UPDATE livetv_login_slots SET holder='other.new' WHERE holder=?", l.holder); err != nil {
		t.Fatal(err)
	}
	raw := strings.NewReader("must not read")
	body := l.guardBody(io.NopCloser(raw), func() {})
	if n, err := body.Read(make([]byte, 1)); n != 0 || err == nil || raw.Len() != len("must not read") || cut.Err() == nil {
		t.Fatal("the old worker read after its line was taken")
	}
	var holder string
	if err := s.o.DB.QueryRowContext(t.Context(), "SELECT holder FROM livetv_login_slots").Scan(&holder); err != nil || holder != "other.new" {
		t.Fatalf("removed replacement holder: %q %v", holder, err)
	}
}

func TestViewerPromiseNeedsContinuousGuard(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) != "" {
		t.Skip("virtual clock uses the in-memory database")
	}
	db := store.OpenTest(t)
	synctest.Test(t, func(t *testing.T) {
		s := testService(t, Options{DB: db, Node: "worker", Alone: func() bool { return false }, AskRenewal: func(_ context.Context, holders []string, _ time.Duration) ([]string, time.Duration) {
			return holders, 0 // peers also lost their database
		}})
		defer s.Close()
		l, cut := placedStream(t, s)
		synctest.Wait()
		conn, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if !l.mayRead() || cut.Err() != nil {
			t.Fatal("cut a running input during a shared outage", l.lost.Load(), cut.Err(), time.Until(l.guard.Load().until))
		}
		pastGuard(l)
		time.Sleep(1800 * time.Millisecond)
		synctest.Wait()
		if l.mayRead() || !l.lost.Load() {
			t.Fatal("an unanswered ownership check resumed a frozen input")
		}
	})
}

func TestViewerRestoresLongLoginBeforeSharing(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) != "" {
		t.Skip("virtual clock uses the in-memory database")
	}
	for _, reason := range []string{"recording", "peer left"} {
		t.Run(reason, func(t *testing.T) {
			db := store.OpenTest(t)
			synctest.Test(t, func(t *testing.T) {
				capable := true
				s := testService(t, Options{DB: db, Node: "worker", Alone: func() bool { return true }, Transferable: func() bool { return capable }})
				defer s.Close()
				l, cut := placedStream(t, s)
				synctest.Wait()
				if time.Until(l.guard.Load().until) > shortPlaceFor {
					t.Fatal("no short guard at first")
				}
				if reason == "recording" {
					s.mu.Lock()
					s.sessions["recording"] = &session{recorder: &dvrRecorder{}}
					s.mu.Unlock()
					defer func() { s.mu.Lock(); delete(s.sessions, "recording"); s.mu.Unlock() }()
				} else {
					capable = false
				}
				s.renewNow(t.Context())
				synctest.Wait()
				var until int64
				if err := db.QueryRowContext(t.Context(), "SELECT until_ms FROM livetv_login_slots WHERE holder=?", l.holder).Scan(&until); err != nil {
					t.Fatal(err)
				}
				if time.Until(time.UnixMilli(until)) != LoginPlaceFor || time.Until(l.guard.Load().until) != LoginPlaceFor-placeGuardMargin {
					t.Fatal("kept a short lease")
				}
				conn, err := db.Conn(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(12 * time.Second)
				conn.Close()
				if cut.Err() != nil {
					t.Fatal("lost ordinary hold")
				}
			})
		})
	}
}
