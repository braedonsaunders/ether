package debrid

import (
	"context"

	"github.com/braedonsaunders/ether/internal/store"
)

// What a Play learns about a copy counts from the moment it knows it, in memory. It is stored
// at once while the database's only writer is free. An index that is built can hold it for
// half a minute, and then it is stored behind: nobody who pressed Play waits for that.

type laterWrite struct {
	write func(context.Context) error
}

// laterWrites is how many of them wait at most.
const laterWrites = 4096

// writeSoon stores what key names. A write for the same key takes the place of one that
// waits, so write must hold for all of it.
func (s *Service) writeSoon(ctx context.Context, key string, write func(context.Context) error) error {
	if s.db == nil {
		return write(ctx)
	}
	if !s.verdictWriter.waits(key) {
		if err := write(store.WithoutSQLiteWriterWait(ctx)); !store.IsDatabaseWriteContention(err) {
			return err
		}
	}
	s.verdictWriter.enqueueLater(s, key, write)
	return nil
}

func (w *verdictWriter) waits(key string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.later[key] != nil
}

func (w *verdictWriter) enqueueLater(s *Service, key string, write func(context.Context) error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	if w.later == nil {
		w.later = make(map[string]*laterWrite)
	}
	if len(w.later) >= laterWrites && w.later[key] == nil {
		s.log.Warn("debrid: too many writes wait for the database; dropped one")
		return
	}
	w.later[key] = &laterWrite{write}
	w.startLocked(s, s.db)
}
