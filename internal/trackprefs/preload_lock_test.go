package trackprefs

import (
	"context"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// When the database refuses, pages take a viewer's choices from memory, many at once and
// while others are kept.
func TestPagesTakeChoicesAtOnceWhenTheDatabaseRefuses(t *testing.T) {
	s := New(store.OpenTest(t))
	refused, cancel := context.WithCancel(t.Context())
	cancel()
	keys := []core.RatingKey{core.MovieKey(1), core.MovieKey(2), core.MovieKey(3)}
	var pages sync.WaitGroup
	for range 4 {
		pages.Go(func() {
			for range 200 {
				if s.PreloadChoices(reqmemo.With(refused), 1, keys) == nil {
					t.Error("the database did not refuse")
				}
				s.cacheChoice(s.choiceSnapshotGeneration(), memoryMemoKey(1, 1, "audio"), storedValue{raw: "de", found: true})
			}
		})
	}
	pages.Wait()
}
