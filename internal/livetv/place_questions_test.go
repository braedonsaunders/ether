package livetv

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

// Two servers without the database never have a counted connection at
// once, and the one that has it has it still afterwards.
func TestAPlaceIsPromisedWhileNobodyReachesTheDatabase(t *testing.T) {
	type cluster struct {
		one, two *Service
		held     *loginLease
		asked    *int
		runOut   func()
		open     func() error
	}
	begin := func(t *testing.T, shown func(holders []string) []string) cluster {
		one := testService(t, Options{Node: "one", Alone: func() bool { return false }})
		held, _ := placedStream(t, one)
		c := cluster{one: one, held: held, asked: new(int)}
		c.two = testService(t, Options{DB: one.o.DB, Node: "two", AskPlaces: func(_ context.Context, node string, holders []string) []string {
			*c.asked++
			if node != "one" {
				t.Errorf("asks %q", node)
			}
			return shown(holders)
		}})
		src := Source{ID: held.source, LoginPool: true, Auth: &SourceAuth{Type: "xtream", Server: "https://panel.example", Username: "one", Password: "secret"},
			Account: &ProviderAccount{Status: "Active", MaxConnections: 1}}
		c.two.setSourceEntry(src.ID, authEntry{pool: &src, at: time.Now()})
		c.runOut = func() {
			t.Helper()
			if _, err := one.o.DB.ExecContext(t.Context(), `UPDATE livetv_login_slots SET until_ms=1`); err != nil {
				t.Fatal(err)
			}
		}
		c.open = func() error {
			_, err := c.two.leaseLogin(t.Context(), src.ID, "https://panel.example/live/one/secret/2.ts", http.Header{})
			return err
		}
		return c
	}
	nothing := func([]string) []string { return nil }
	busy := func(t *testing.T, c cluster, want bool) {
		t.Helper()
		if err := c.open(); want && !errors.Is(err, ErrProviderBusy) || !want && err != nil {
			t.Fatalf("the second server gets %v, busy wanted: %v", err, want)
		}
	}

	t.Run("a promise holds when the place has run out", func(t *testing.T) {
		c := begin(t, nothing)
		c.two.PromisePlaces("one", c.one.HeldPlaces())
		c.runOut()
		busy(t, c, true)
		if !renewed(t, c.one, c.held) {
			t.Fatal("back again, the first server has lost its place")
		}
	})
	t.Run("a later question that names fewer takes nothing back", func(t *testing.T) {
		c := begin(t, nothing)
		c.two.PromisePlaces("one", c.one.HeldPlaces())
		c.two.PromisePlaces("one", nil)
		c.runOut()
		busy(t, c, true)
	})
	t.Run("nobody promises a third server's places", func(t *testing.T) {
		c := begin(t, nothing)
		c.two.PromisePlaces("other", c.one.HeldPlaces())
		c.runOut()
		busy(t, c, false)
	})
	t.Run("nobody is asked about a place that has not run out", func(t *testing.T) {
		c := begin(t, nothing)
		busy(t, c, true)
		if *c.asked != 0 {
			t.Errorf("asked %d times", *c.asked)
		}
	})
	t.Run("its server still shows it", func(t *testing.T) {
		var c cluster
		c = begin(t, func(holders []string) []string { return c.one.ShownPlaces(append(holders, "one.other")) })
		c.runOut()
		busy(t, c, true)
		if !renewed(t, c.one, c.held) {
			t.Fatal("the first server has lost its place")
		}
	})
	t.Run("its server doesn't know it or doesn't answer", func(t *testing.T) {
		c := begin(t, nothing)
		c.runOut()
		busy(t, c, false)
		if *c.asked != 1 {
			t.Errorf("asked %d times", *c.asked)
		}
	})
	t.Run("a place of the server's own from before a restart", func(t *testing.T) {
		c := begin(t, nothing)
		c.runOut()
		if _, err := c.one.o.DB.ExecContext(t.Context(), `UPDATE livetv_login_slots SET holder='two.before'`); err != nil {
			t.Fatal(err)
		}
		busy(t, c, false)
		if *c.asked != 0 {
			t.Error("a server asks about its own place")
		}
	})
}
