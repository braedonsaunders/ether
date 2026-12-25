package resolver

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	maxSearchRefills   = 2
	searchRefillBudget = 45 * time.Second
	refillRetryDelay   = 15 * time.Minute
	detailBudgetRetry  = 5 * time.Minute
)

var (
	_ core.SearchCacheRefiller       = (*Service)(nil)
	_ core.WarmupSearchCacheRefiller = (*Service)(nil)

	errSpeculativePaused = errors.New("speculative search paused after a budget refusal")
)

type refillSearchContextKey struct{}

// refillSources is between a title and who is asked in the key of a refill.
const refillSources = "|sources:"

// RefillSearchCache recovers picker candidates for a viewer's open detail
// page from already-discovered sources. It never waits for capacity. The answer is
// for whoever opens the title, so it asks all that some profile in use may use.
func (s *Service) RefillSearchCache(title *core.Title) <-chan struct{} {
	if title == nil || title.Key.IsPluginKey() {
		return nil
	}
	req := s.cachedSearchRequest(title)
	req.Sources = s.householdSources()
	if title.IsReleased(s.now()) {
		if entry, ok := s.searchEntryFor(req); ok {
			ctx := context.WithValue(s.bgCtx, requestBookkeepingKey{}, true)
			ctx = core.WithCachedIndexerSearch(core.WithIndexerPurpose(ctx, core.IndexerPurposeDetail))
			s.observeReleaseSearch(ctx, title, entry.results)
		}
	}
	return s.startSearchRefill(title, req, core.IndexerPurposeDetail)
}

// RefillWarmupSearchCache recovers picker candidates for a remembered source.
func (s *Service) RefillWarmupSearchCache(title *core.Title) <-chan struct{} {
	if title == nil || title.Key.IsPluginKey() {
		return nil
	}
	req := s.cachedSearchRequest(title)
	req.Sources = s.householdSources()
	return s.startSearchRefill(title, req, core.IndexerPurposeWarmup)
}

// A real Play can start on a ready source while one discovery fills the
// fallback cache. It has its own key and never joins a detail refill.
func (s *Service) startSearchRefill(title *core.Title, req core.SearchRequest, purpose string) <-chan struct{} {
	queryKey := searchCacheKey(req)
	key := queryKey
	if policy := req.Sources.Key(); policy != "" {
		key += refillSources + policy
	}
	play := purpose == core.IndexerPurposePlayback
	if play {
		key += "/play"
	}
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	if s.bgClosed {
		return nil
	}
	if done := s.refills[key]; done != nil {
		return done
	}
	if s.now().Before(s.refillRetryAfter[key]) || len(s.refills) >= maxSearchRefills {
		return nil
	}
	if ls := s.activeLiveSearch(queryKey); ls != nil {
		ls.mu.Lock()
		running := !ls.done && ls.req.Sources.Covers(req.Sources)
		ls.mu.Unlock()
		if running {
			return nil
		}
	}
	entry, cached := s.searchEntryFor(req)
	// An incomplete answer cannot fill the version menu, so it must not
	// block the detail refill that would complete it.
	if cached && (play && !entry.incomplete || !play && entry.completeForVersionSlots(req.Sources)) {
		return nil
	}
	if s.refills == nil {
		s.refills = make(map[string]chan struct{})
	}
	done := make(chan struct{})
	s.refills[key] = done
	requestCtx := core.WithIndexerPurpose(s.bgCtx, purpose)
	searchCtx := requestCtx
	var write *searchWrite
	if !play {
		write = s.beginSearchWrite(req)
		searchCtx = core.WithUnattendedSearch(searchCtx)
		searchCtx = context.WithValue(searchCtx, refillSearchContextKey{}, write)
	}
	ctx, cancel := context.WithTimeout(searchCtx, searchRefillBudget)
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		defer close(done)
		defer cancel()
		if write != nil {
			defer s.endSearchWrite(write)
		}
		if play {
			s.warmSeaDexForPlayback(title, req)
		}
		results, _, err := s.searchCached(ctx, req, play && cached)
		if err == nil && len(results) > 0 {
			if title.IsReleased(s.now()) && (play || purpose == core.IndexerPurposeDetail) {
				// The refill was requested by Play or an open detail page.
				// Keep its lookup cache-only where required, and record the
				// answer with the intent that requested it.
				observationCtx, cancelObservation := context.WithTimeout(requestCtx, 2*time.Second)
				if !play {
					observationCtx = core.WithCachedIndexerSearch(observationCtx)
				}
				s.observeReleaseSearch(observationCtx, title, results)
				cancelObservation()
			}
			s.warmReleaseTitlesForSearch(title, req, results)
		}
		s.bgMu.Lock()
		defer s.bgMu.Unlock()
		if s.refills[key] != done {
			return
		}
		delete(s.refills, key)
		if err != nil && ctx.Err() == nil {
			if s.refillRetryAfter == nil {
				s.refillRetryAfter = make(map[string]time.Time)
			}
			boundMap(s.refillRetryAfter, maxSearchCache, func(until time.Time) bool { return !s.now().Before(until) })
			s.refillRetryAfter[key] = s.now().Add(refillRetryDelay)
		}
	}()
	return done
}

func (s *Service) speculativeBudgetPaused(ctx context.Context) bool {
	if !core.SpeculativeIndexerWork(ctx) {
		return false
	}
	purpose := core.IndexerPurpose(ctx)
	s.bgMu.Lock()
	until := s.speculativeBudgetUntil[purpose]
	s.bgMu.Unlock()
	return s.now().Before(until)
}

func (s *Service) noteSpeculativeBudgetExhausted(ctx context.Context) {
	// An admitted search has an allowance of its own. Spending it says
	// nothing about what other background work may still ask.
	if !core.SpeculativeIndexerWork(ctx) || core.AdmittedBackgroundSearch(ctx) {
		return
	}
	purpose := core.IndexerPurpose(ctx)
	s.bgMu.Lock()
	if s.speculativeBudgetUntil == nil {
		s.speculativeBudgetUntil = make(map[string]time.Time)
	}
	s.speculativeBudgetUntil[purpose] = s.now().Add(detailBudgetRetry)
	s.bgMu.Unlock()
}
