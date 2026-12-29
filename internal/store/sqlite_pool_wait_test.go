package store

import (
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Somebody who waits long for a connection says in the log who has them, once a minute.
func TestALongWaitSaysWhoHasTheConnections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var lines []string
		before := slog.Default()
		slog.SetDefault(slog.New(lineLog{add: func(line string) { lines = append(lines, line) }}))
		defer slog.SetDefault(before)
		pool, _ := newTestConns(2)
		pool.gate = new(writeGate)
		defer pool.close()
		first, err := pool.take(t.Context(), false)
		if err != nil {
			t.Fatal(err)
		}
		second, err := pool.take(t.Context(), false)
		if err != nil {
			t.Fatal(err)
		}
		pool.gate.connOpened(first)
		first.beginsReading("SELECT COUNT(*)\n FROM catalog_titles")
		wait := func(long time.Duration) {
			t.Helper()
			served := make(chan error)
			go func() {
				conn, err := pool.take(t.Context(), false)
				if err == nil {
					err = pool.put(conn, true)
				}
				served <- err
			}()
			time.Sleep(long)
			synctest.Wait()
			if err := pool.put(second, true); err != nil {
				t.Fatal(err)
			}
			if err := <-served; err != nil {
				t.Fatal(err)
			}
			if second, err = pool.take(t.Context(), false); err != nil {
				t.Fatal(err)
			}
		}
		wait(poolWaitTold - time.Second)
		if len(lines) != 0 {
			t.Errorf("a short wait was told: %v", lines)
		}
		wait(poolWaitTold + time.Second)
		wait(poolWaitTold + time.Second)
		if len(lines) != 1 {
			t.Fatalf("%d lines: %v", len(lines), lines)
		}
		for _, want := range []string{"waits long for a connection", "in_use=2", "waiting=1", "most=2", "SELECT COUNT(*) FROM catalog_titles"} {
			if !strings.Contains(lines[0], want) {
				t.Errorf("no %q in %s", want, lines[0])
			}
		}
		time.Sleep(poolWaitQuiet)
		wait(poolWaitTold + time.Second)
		if len(lines) != 2 {
			t.Errorf("%d lines a minute later", len(lines))
		}
	})
}
