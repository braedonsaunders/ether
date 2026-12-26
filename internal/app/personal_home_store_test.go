package app

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// Homes of many viewers are saved at once, by the pages and by the check of who gets Live
// TV, while the writer stores the ones before. What they share must stand that: a map that
// is read and written at once ends the whole server.
func TestManyPersonalHomesAreSavedAtOnce(t *testing.T) {
	a := &App{db: store.OpenTest(t), log: quietLog()}
	a.initPersonalHomeWriter()
	defer func() {
		for _, end := range a.closers {
			end()
		}
	}()
	disk := personalHomeDisk{a}
	var savers sync.WaitGroup
	for saver := range int64(8) {
		savers.Go(func() {
			for n := range 200 {
				if err := disk.SavePersonalHome(context.WithoutCancel(t.Context()), "jellyfin", saver%4, "1\nx", fmt.Append(nil, n/20)); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	savers.Wait()
}
