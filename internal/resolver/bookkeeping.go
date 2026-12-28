package resolver

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	// bookkeepingSearches bounds the stored searches that wait for the writer,
	// bookkeepingSeen the copies that searches found (some 1.5 KB each), and
	// defaultBookkeepingLimit all that waits.
	bookkeepingSearches     = 256
	bookkeepingSeen         = 25_000
	defaultBookkeepingLimit = 8192
)

type requestBookkeepingKey struct{}

type bookkeepingContext struct {
	context.Context
	values context.Context
}

func (c bookkeepingContext) Value(key any) any {
	if v := c.Context.Value(key); v != nil {
		return v
	}
	return c.values.Value(key)
}

func (s *Service) observeSearchResults(ctx context.Context, title *core.Title, results []core.Release) {
	if s.persistSearch != nil {
		releases := slices.Clone(results)
		// Once an observation commits, a later timeout cannot send it back to
		// the front of a potentially large indexer answer.
		s.enqueueBookkeeping(ctx, func(ctx context.Context) error {
			purpose := core.IndexerPurpose(ctx)
			if !core.UnattendedIndexerSearch(ctx) && (core.ExplicitPlay(ctx) ||
				purpose == core.IndexerPurposePlayback || purpose == core.IndexerPurposeConsole || purpose == core.IndexerPurposeDetail) {
				return s.persistSearch(ctx, title, releases)
			}
			for len(releases) != 0 {
				if err := s.persistSearch(ctx, title, releases[:1]); err != nil {
					return err
				}
				releases = releases[1:]
			}
			return nil
		}, bookkeepingJob{seen: len(results)})
	}
	if s.searchObserved != nil {
		observed := slices.Clone(results)
		s.enqueueBookkeeping(ctx, func(ctx context.Context) error {
			s.searchObserved(ctx, title, observed)
			return nil
		}, bookkeepingJob{seen: len(results)})
	}
}

type bookkeepingJob struct {
	write   func(context.Context) error
	history []historyWork
	choice  bool
	// keep marks a write that is never displaced from a full queue (a
	// title's release set: one queued job per title at most).
	keep bool
	seen int // the copies of a search it holds
}

// units weighs a job in the queue bound; a stored search weighs by its size.
func (j bookkeepingJob) units() int {
	n := 0
	for _, h := range j.history {
		n++
		if !h.skipSearch {
			n += len(h.trace.Candidates) / historySearchUnit
		}
	}
	return max(1, n)
}

// backgroundOnly reports a job of background search rows only, a write
// stream full search history added.
func (j bookkeepingJob) backgroundOnly() bool {
	return len(j.history) > 0 && !slices.ContainsFunc(j.history, func(h historyWork) bool { return !h.trace.Speculative })
}

func (j bookkeepingJob) withoutSearch() bookkeepingJob {
	j.history = slices.Clone(j.history)
	for i := range j.history {
		// The history row shows these few candidates; the others go now, not
		// only when the row is written.
		j.history[i].trace, j.history[i].skipSearch = compactTrace(j.history[i].trace), true
	}
	return j
}

// Client admission must not wait for optional evidence/history writes behind
// the catalog's SQLite writer. Keep a queue and one lazy worker; idle
// resolvers have no worker. Memory state is updated before enqueuing persistence.
func (s *Service) persistBookkeeping(ctx context.Context, write func(context.Context)) {
	s.persistWrite(ctx, func(ctx context.Context) error {
		write(ctx)
		return nil
	})
}

func (s *Service) persistWrite(ctx context.Context, write func(context.Context) error) {
	s.enqueueBookkeeping(ctx, write, bookkeepingJob{})
}

func (s *Service) observeReleaseSearch(ctx context.Context, title *core.Title, releases []core.Release) {
	if len(releases) != 0 {
		s.observeSearchResults(ctx, title, releases)
	}
}

// A full optional-bookkeeping queue must not discard the selected release.
func (s *Service) persistChoice(ctx context.Context, write func(context.Context) error) {
	s.enqueueBookkeeping(ctx, write, bookkeepingJob{choice: true})
}

func (s *Service) enqueueBookkeeping(ctx context.Context, write func(context.Context) error, job bookkeepingJob) {
	if foreground, _ := ctx.Value(requestBookkeepingKey{}).(bool); !foreground || s.db == nil {
		if err := write(ctx); err != nil {
			s.log.Debug("resolver bookkeeping write", "err", err)
		}
		return
	}
	values := store.DetachQueryStats(context.WithValue(context.WithoutCancel(ctx), requestBookkeepingKey{}, false))
	job.write = func(attempt context.Context) error {
		return write(bookkeepingContext{Context: attempt, values: values})
	}
	s.queueBookkeeping(job)
}

func (s *Service) queueBookkeeping(job bookkeepingJob) {
	s.bgMu.Lock()
	if s.bgClosed {
		s.bgMu.Unlock()
		return
	}
	units := job.units()
	if len(job.history) != 0 {
		searches := units
		for _, pending := range s.bookkeeping {
			if len(pending.history) != 0 {
				searches += pending.units()
			}
		}
		// Only the stored searches are large. When many of them wait, a history
		// row goes on without its search. That of a search nobody waited for is
		// left out: the title's next one replaces it anyway.
		if searches > bookkeepingSearches {
			if job.backgroundOnly() {
				waiting := len(s.bookkeeping)
				s.historyDropped.Add(int64(len(job.history)))
				s.bgMu.Unlock()
				s.log.Warn("resolver bookkeeping is behind; left out a background search", "waiting", waiting)
				return
			}
			job = job.withoutSearch()
			units = job.units()
		}
	}
	if job.seen > 0 {
		seen := job.seen
		for _, pending := range s.bookkeeping {
			seen += pending.seen
		}
		// The next search finds again what an earlier one had seen, unlike a mark
		// or a verdict. So these lists have a limit of their own, and the oldest go.
		for seen > bookkeepingSeen {
			index := slices.IndexFunc(s.bookkeeping, func(pending bookkeepingJob) bool { return pending.seen > 0 })
			if index < 0 {
				break
			}
			seen -= s.bookkeeping[index].seen
			s.removeBookkeepingLocked(index)
			s.log.Warn("resolver bookkeeping is behind; left out what an earlier search had found", "copies", bookkeepingSeen)
		}
	}
	limit := cmp.Or(s.bookkeepingLimit, defaultBookkeepingLimit)
	for s.bookkeepingSize+units > limit && len(s.bookkeeping) > 0 {
		// Every write waits for its turn: a verdict, a mark or a history row
		// that is not stored is missing after a restart. Only a database that is
		// away for hours gets here. Prefer to replace old diagnostics before a
		// selected release. A kept write is never replaced.
		index := -1
		if !job.choice {
			index = slices.IndexFunc(s.bookkeeping, func(pending bookkeepingJob) bool { return !pending.choice && !pending.keep })
		}
		if index < 0 {
			index = slices.IndexFunc(s.bookkeeping, func(pending bookkeepingJob) bool { return !pending.keep })
		}
		if index < 0 {
			break
		}
		s.historyDropped.Add(int64(len(s.bookkeeping[index].history)))
		s.removeBookkeepingLocked(index)
		s.log.Warn("resolver bookkeeping queue full; replaced an older write", "capacity", limit)
	}
	s.bookkeepingSize += units
	if len(job.history) != 0 && len(s.bookkeeping) != 0 {
		tail := &s.bookkeeping[len(s.bookkeeping)-1]
		const historyBatchSize = 8
		if len(tail.history) > 0 && len(tail.history)+len(job.history) <= historyBatchSize {
			tail.history = append(tail.history, job.history...)
			s.bgMu.Unlock()
			return
		}
	}
	s.bookkeeping = append(s.bookkeeping, job)
	if s.bookkeepingRunning {
		s.bgMu.Unlock()
		return
	}
	s.bookkeepingRunning = true
	s.bookkeepingIdle = make(chan struct{})
	s.bgWG.Add(1)
	s.bgMu.Unlock()
	go func() {
		defer s.bgWG.Done()
		for {
			s.bgMu.Lock()
			if s.bookkeepingCtx.Err() != nil || len(s.bookkeeping) == 0 {
				s.bookkeeping = nil
				s.bookkeepingSize = 0
				s.bookkeepingRunning = false
				close(s.bookkeepingIdle)
				s.bgMu.Unlock()
				return
			}
			next := s.bookkeeping[0]
			s.bookkeepingSize -= next.units()
			s.bookkeeping[0] = bookkeepingJob{}
			s.bookkeeping = s.bookkeeping[1:]
			s.bgMu.Unlock()
			write := next.write
			if len(next.history) != 0 {
				write = func(ctx context.Context) error { return s.writeHistory(ctx, next.history) }
			}
			if err := store.RetryWrite(s.bookkeepingCtx, 2*time.Second, write); err != nil {
				s.historyDropped.Add(int64(len(next.history)))
				s.log.Warn("resolver bookkeeping write unfinished", "err", err)
			}
		}
	}()
}

func (s *Service) removeBookkeepingLocked(index int) {
	s.bookkeepingSize -= s.bookkeeping[index].units()
	copy(s.bookkeeping[index:], s.bookkeeping[index+1:])
	s.bookkeeping[len(s.bookkeeping)-1] = bookkeepingJob{}
	s.bookkeeping = s.bookkeeping[:len(s.bookkeeping)-1]
}

// flushBookkeeping is a deterministic barrier for evidence readers in tests.
// It waits for the current queue to drain, without joining unrelated discovery.
func (s *Service) flushBookkeeping(ctx context.Context) error {
	s.bgMu.Lock()
	idle := s.bookkeepingIdle
	s.bgMu.Unlock()
	if idle == nil {
		return nil
	}
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
