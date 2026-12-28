package app

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// Homes that are stored already are looked up by the pages and by the check of who gets
// Live TV, while the writer adds the ones it has stored. What they share must stand that: a
// map that is read and written at once ends the whole server.
func TestSavingAHomeWhileOthersAreStored(t *testing.T) {
	a := &App{db: store.OpenTest(t), log: quietLog()}
	a.initPersonalHomeWriter()
	defer func() {
		for _, end := range a.closers {
			end()
		}
	}()
	ctx := t.Context()
	key := func(viewer int64) personalHomeKey { return homeDiskKey("jellyfin", viewer, "1\nx") }
	stored := []byte("the same")
	if err := a.storePersonalHome(ctx, key(1), personalHomeWrite{config: "1\nx", body: string(stored)}); err != nil {
		t.Fatal(err)
	}
	var done atomic.Bool
	var savers sync.WaitGroup
	for range 4 {
		savers.Go(func() {
			for !done.Load() {
				if err := (personalHomeDisk{a}).SavePersonalHome(ctx, "jellyfin", 1, "1\nx", stored); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	for n := range 300 {
		if err := a.storePersonalHome(ctx, key(int64(2+n%50)), personalHomeWrite{config: "1\nx", body: fmt.Sprint(n)}); err != nil {
			t.Error(err)
			break
		}
	}
	done.Store(true)
	savers.Wait()
}
