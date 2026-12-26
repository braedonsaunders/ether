package livetv

import (
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Two servers on one database learn the same files at the same time. Rows that each
// takes in an order of its own make them wait for each other on PostgreSQL.
func TestTwoServersKeepTheSameFacts(t *testing.T) {
	db := store.OpenTest(t)
	learned := map[core.RatingKey]titleFact{}
	for n := range 60 {
		learned[core.EpisodeKey(7, 1, n+1)] = titleFact{length: time.Minute, voice: time.Minute}
	}
	var servers sync.WaitGroup
	for range 2 {
		s := testService(t, Options{DB: db})
		servers.Go(func() {
			for range 20 {
				if err := s.keepFacts(t.Context(), nil, learned); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	servers.Wait()
}
