package app

import (
	"context"
	"errors"
	"os"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestStartSettles(t *testing.T) {
	settled := func(t *testing.T, busy func(since time.Duration) bool, want time.Duration) {
		t.Helper()
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			if err := awaitSettled(t.Context(), func() bool { return busy(time.Since(start)) }); err != nil {
				t.Fatal(err)
			}
			if took := time.Since(start); took < want-200*time.Millisecond || took > want+200*time.Millisecond {
				t.Fatalf("settled after %v, want %v", took, want)
			}
		})
	}
	settled(t, func(time.Duration) bool { return false }, upgradeHeadStart)
	settled(t, func(since time.Duration) bool { return since < 20*time.Second }, upgradeHeadStart)
	// Tries that follow each other closely count as one.
	settled(t, func(since time.Duration) bool {
		return since < 70*time.Second && since%(15*time.Second) > 2*time.Second
	}, 70*time.Second+settledAfter)
	settled(t, func(time.Duration) bool { return true }, settleLimit)
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		if err := awaitSettled(ctx, func() bool { return false }); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("a stopping server settled: %v", err)
		}
	})
}

func TestJobsWaitForTheStartToSettle(t *testing.T) {
	ran := make(chan struct{}, 1)
	job := func(context.Context) { ran <- struct{}{} }
	(&App{}).whenSettled(job)(t.Context()) // nothing to wait for
	<-ran

	a := &App{settled: make(chan struct{})}
	stopped, stop := context.WithCancel(t.Context())
	stop()
	a.whenSettled(job)(stopped)
	select {
	case <-ran:
		t.Fatal("a job ran before the start had settled")
	default:
	}
	close(a.settled)
	a.whenSettled(job)(t.Context())
	<-ran
}

// What is due by itself waits for the people of a start, and what the owner asks for in the
// console doesn't. It is done in the end.
func TestMaintenanceWaitsForTheStartToSettle(t *testing.T) {
	for _, asked := range []bool{false, true} {
		ctx, stop := context.WithCancel(t.Context())
		cfg, err := config.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := cfg.Update(func(c *config.Config) error {
			c.Updates.MaintenanceStart, c.Updates.MaintenanceEnd = "00:00", "00:00"
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		a := &App{db: store.OpenTest(t), cfg: cfg, log: quietLog(), cluster: cluster.NewSolo(cluster.Local{}, nil), settled: make(chan struct{})}
		later, due := time.Now().Add(time.Hour), time.Now().Add(-time.Minute)
		for id, next := range map[string]time.Time{"retention": later, "database": later, "vault": due} {
			if err := a.saveMaintenance(ctx, id, due.Add(-24*time.Hour), next, "", nil); err != nil {
				t.Fatal(err)
			}
		}
		ran := make(chan bool, 4)
		a.vaultCompact = func(context.Context) error { ran <- a.startIsSettled(); return nil }
		if asked {
			a.maintenance.request = &maintenanceRequest{id: "vault", confirmed: true}
		}
		done := make(chan struct{})
		go func() { defer close(done); a.runMaintenance(ctx) }()
		if !asked {
			for {
				a.maintenance.mu.Lock()
				ready := a.maintenance.wake != nil
				a.maintenance.mu.Unlock()
				if ready {
					break
				}
				runtime.Gosched()
			}
			close(a.settled)
		}
		if settled := <-ran; settled == asked {
			t.Errorf("asked for by the owner %t, and it ran once the start had settled %t", asked, settled)
		}
		stop()
		<-done
		a.background.Close()
		cfg.Close()
	}
}

// Work that nobody waits for begins on any database, and at the latest after settleLimit,
// also where somebody asks for pages all the time. A page that is built counts, a request on
// PostgreSQL as well as one that reads SQLite's catalogue.
func TestStartSettlesOnABusyServer(t *testing.T) {
	for _, dialect := range []store.Dialect{store.SQLite, store.Postgres} {
		t.Run(string(dialect), func(t *testing.T) {
			db := store.OpenTest(t)
			if dialect == store.Postgres {
				dsn := os.Getenv(store.TestPostgresEnv)
				if dsn == "" {
					t.Skip("set " + store.TestPostgresEnv + " to run PostgreSQL tests")
				}
				var err error
				if db, err = store.OpenTestPostgres(t.Context(), dsn); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { db.Close() })
			}
			synctest.Test(t, func(t *testing.T) {
				a := &App{db: db, settled: make(chan struct{}), log: quietLog()}
				done := a.beginPageBuild()
				defer done()
				if !a.somebodyWaits() {
					t.Fatal("a page that is built doesn't count")
				}
				began := time.Now()
				var background backgroundGroup
				a.settleStart(t.Context(), &background)
				var ran time.Duration
				a.whenSettled(func(context.Context) { ran = time.Since(began) })(t.Context())
				if ran < settleLimit || ran > settleLimit+time.Second {
					t.Errorf("the work began after %s, want %s", ran, settleLimit)
				}
				background.Wait()
			})
		})
	}
}
