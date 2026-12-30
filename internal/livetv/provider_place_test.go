package livetv

import (
	"context"
	"errors"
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
		{name: "six seconds", held: 16 * time.Second, lives: true}, // the first renewal is due after ten
		{name: "forty seconds", held: 40 * time.Second, lives: true, failed: 1},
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

// The place itself, on either database: it goes on for its holder while it
// counts, and for nobody else.
func TestLoginPlaceRenewal(t *testing.T) {
	s := testService(t, Options{})
	l, _ := placedStream(t, s)
	renewed := func(when string, now time.Time, want bool) {
		t.Helper()
		if held, err := s.renewLoginSlot(t.Context(), l, now); err != nil || held != want {
			t.Fatalf("%s: held %v, want %v (%v)", when, held, want, err)
		}
	}
	start := time.Now()
	renewed("after ten seconds", start.Add(10*time.Second), true)
	renewed("just before it runs out", start.Add(54*time.Second), true)
	renewed("after it has run out, and nobody took it", start.Add(200*time.Second), true)
	// It ran out while the database was away, and a second stream comes first.
	if _, err := s.o.DB.ExecContext(t.Context(), `UPDATE livetv_login_slots SET until_ms=1`); err != nil {
		t.Fatal(err)
	}
	s.loginPool.mu.Lock()
	l.until = start
	s.loginPool.mu.Unlock()
	if other, err := s.leaseLogin(t.Context(), l.source, "https://panel.example/live/one/secret/2.ts", http.Header{}); !errors.Is(err, ErrProviderBusy) {
		t.Fatalf("the only connection was given to a second stream: %v, %v", other, err)
	}
	if _, err := s.o.DB.ExecContext(t.Context(), `UPDATE livetv_login_slots SET holder='another node'`); err != nil {
		t.Fatal(err)
	}
	renewed("when somebody else has it", start.Add(60*time.Second), false)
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
		return l.until
	}
	s.loginPool.mu.Lock()
	l.until = time.Now()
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
	if slot, _, err := s.claimLoginSlot(t.Context(), l.source, l.login, "second", nil, 1, 0); err != nil || slot >= 0 {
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
	if l.until.UnixMilli() > saved {
		t.Fatalf("the cut-off server goes on until %d, its place counts until %d", l.until.UnixMilli(), saved)
	}
	if _, err := one.o.DB.ExecContext(t.Context(), `UPDATE livetv_login_slots SET until_ms=1`); err != nil {
		t.Fatal(err)
	}
	if err := open(); err != nil {
		t.Fatalf("the place has run out: %v", err)
	}
	if held, err := one.renewLoginSlot(t.Context(), l, time.Now()); err != nil || held {
		t.Fatalf("back again, the first server takes the place from the second: %v, %v", held, err)
	}
}
