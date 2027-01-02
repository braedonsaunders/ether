package usenet

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// A check that nobody answers gives all but one of its connections back once another one
// waits for them, and asks everything again when the answers come.
func TestSilentCheckLeavesConnectionsToOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := stallTestProvider("a", false)
		p.Connections = 10
		f, _ := newSilentArticles(t, p)
		var slow []string
		for i := range 200 {
			slow = append(slow, fmt.Sprintf("slow%d@x", i))
		}
		ctx, cancel := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() { _ = f.StatStream(ctx, slow, func(string, bool) bool { return true }) })
		}
		synctest.Wait()
		asked := time.Now()
		n := 0
		if err := f.StatStream(t.Context(), []string{"good1@x", "good2@x"}, func(string, bool) bool { n++; return true }); err != nil || n != 2 {
			t.Fatalf("the check of the good copy: %d answers, %v", n, err)
		}
		if took := time.Since(asked); took > statSilence+5*statSilenceCheck {
			t.Fatalf("it waited %s for a connection", took)
		}
		cancel()
		wg.Wait()
	})
}

// A provider that takes long over each question is not silent: its check keeps its
// connections, also while others wait for one.
func TestSlowAnswersKeepTheirConnections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := stallTestProvider("a", false)
		p.Connections = 10
		f, s := newSilentArticles(t, p)
		var wg sync.WaitGroup
		for n := range 3 {
			var ids []string
			for i := range 100 {
				ids = append(ids, fmt.Sprintf("late%d.%d@x", n, i))
			}
			wg.Go(func() {
				got := 0
				if err := f.StatStream(t.Context(), ids, func(string, bool) bool { got++; return true }); err != nil || got != len(ids) {
					t.Errorf("%d answers, %v", got, err)
				}
			})
		}
		wg.Wait()
		time.Sleep(10 * time.Second) // what was asked twice ends
		if n := s.dials.Load(); n > 20 {
			t.Fatalf("%d connections opened, want about the 10 of the account", n)
		}
	})
}
