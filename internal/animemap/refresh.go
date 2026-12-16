package animemap

import (
	"context"
	"errors"
	"io"
	"maps"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

var feedNames = [feedCount]string{"Fribb", "Anime-Lists XML", "anime-offline-database"}

const (
	primaryFeed = iota
	xmlFeed
	offlineFeed
	feedCount
)

type feedState struct {
	records     []*rawRecord
	lastSuccess time.Time
	lastAttempt time.Time
	retryAt     time.Time
	err         error
}

func (f *feedState) fail(at time.Time, err error) {
	f.lastAttempt = at
	f.retryAt = at.Add(failureBackoff)
	f.err = err
}

type feedConfig struct {
	url   string
	parse func(io.Reader) ([]*rawRecord, error)
}

func (s *Service) feedConfigs() [feedCount]feedConfig {
	return [feedCount]feedConfig{
		{s.opts.URL, parseFribbRecords},
		{s.opts.AnimeListsURL, parseAnimeListsRecords},
		{s.opts.OfflineDatabaseURL, parseOfflineDatabaseRecords},
	}
}

// load refreshes due feeds on demand. One lookup owns the refresh, while
// concurrent callers wait and cached lookups continue to use the old index.
func (s *Service) load(ctx context.Context) (*index, error) {
	if core.KeepWork(ctx) {
		if idx := s.idx.Load(); idx != nil {
			return idx, nil
		}
		return s.refreshKeep(ctx)
	}
	configs := s.feedConfigs()
	for {
		s.mu.Lock()
		s.loadDiskLocked()
		now := s.opts.Now()
		var due [feedCount]bool
		anyDue := false
		for i, config := range configs {
			due[i] = config.url != "" && !now.Before(s.feeds[i].retryAt)
			anyDue = anyDue || due[i]
		}
		if !anyDue {
			idx := s.idx.Load()
			s.mu.Unlock()
			if idx == nil {
				return nil, ErrUnavailable
			}
			return idx, nil
		}
		if wait := s.loading; wait != nil {
			s.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		done := make(chan struct{})
		s.loading = done
		previous, oldIndex, legacy := s.feeds, s.idx.Load(), s.legacy
		s.mu.Unlock()

		next, idx := s.refresh(context.Background(), configs, due, previous, oldIndex, legacy)
		if s.opts.CacheDir != "" && (idx != nil || (oldIndex != nil && !legacy)) {
			if err := s.writeDiskCache(next); err != nil {
				s.opts.Logger.Warn("anime id mapping cache write failed", "err", err)
			}
		}

		s.mu.Lock()
		s.feeds = next
		if idx != nil {
			idx.generation = 1
			if oldIndex != nil {
				idx.generation = oldIndex.generation + 1
			}
			s.idx.Store(idx)
			s.legacy = false
		}
		idx = s.idx.Load()
		s.loading = nil
		close(done)
		s.mu.Unlock()
		if idx == nil {
			return nil, ErrUnavailable
		}
		return idx, nil
	}
}

// Cached hits remain usable. A miss is authoritative only on a current map.
func (s *Service) expired(idx *index) bool {
	return !s.opts.Now().Before(idx.asOf.Add(s.opts.TTL))
}

func (s *Service) refreshKeep(ctx context.Context) (*index, error) {
	idx, err := s.keepLoad.DoDetached(ctx, struct{}{}, s.loadForKeep)
	if err != nil {
		core.NoteKeepEvidenceGap(ctx)
	}
	return idx, err
}

// A Keep fetch must not own the ordinary loading channel or publish
// per-feed failure deadlines. A concurrent ordinary refresh wins publication.
func (s *Service) loadForKeep(ctx context.Context) (*index, error) {
	old := s.idx.Load()
	if old != nil && !s.expired(old) {
		return old, nil
	}
	// Decode on private state. A Play must never take a lock behind a
	// Keep disk read, even if the startup warm-up has not yet run.
	if old == nil && s.opts.CacheDir != "" {
		disk := &Service{opts: s.opts}
		disk.loadDiskLocked()
		if idx := disk.idx.Load(); idx != nil && !s.expired(idx) {
			s.mu.Lock()
			if s.idx.Load() == nil && s.loading == nil && !s.diskChecked {
				s.feeds, s.legacy, s.diskChecked = disk.feeds, disk.legacy, true
				s.idx.Store(idx)
			}
			current := s.idx.Load()
			s.mu.Unlock()
			if current != nil && !s.expired(current) {
				return current, nil
			}
			return idx, nil
		}
	}
	if s.opts.Now().Before(s.keepRetry) {
		return nil, ErrUnavailable
	}
	configs := s.feedConfigs()
	var due [feedCount]bool
	for i, c := range configs {
		due[i] = c.url != ""
	}
	next, idx := s.refresh(ctx, configs, due, [feedCount]feedState{}, nil, false)
	s.keepRetry = s.opts.Now().Add(s.opts.TTL)
	if idx == nil || !hasPrimaryMappings(idx) || ctx.Err() != nil {
		return nil, ErrUnavailable
	}
	for i, state := range next {
		if due[i] && (state.err != nil || len(state.records) == 0) {
			return nil, ErrUnavailable
		}
	}
	s.mu.Lock()
	if current := s.idx.Load(); current != old || s.loading != nil {
		s.mu.Unlock()
		if current != nil && !s.expired(current) {
			return current, nil
		}
		return idx, nil
	}
	idx.generation = 1
	if old != nil {
		idx.generation = old.generation + 1
	}
	s.legacy = false
	s.feeds = next
	s.diskChecked = true
	s.idx.Store(idx)
	s.mu.Unlock()
	if s.opts.CacheDir != "" {
		if err := s.writeDiskCache(next); err != nil {
			s.opts.Logger.Warn("anime id mapping cache write failed", "err", err)
		}
	}
	return idx, nil
}

func (s *Service) refresh(parent context.Context, configs [feedCount]feedConfig, due [feedCount]bool, previous [feedCount]feedState, oldIndex *index, legacy bool) ([feedCount]feedState, *index) {
	// The refresh deadline is shared and independent of the initiating caller.
	ctx, cancel := context.WithTimeout(parent, s.opts.Timeout)
	defer cancel()
	next := previous
	var (
		wg      sync.WaitGroup
		results [feedCount]struct {
			records []*rawRecord
			err     error
		}
	)
	for i, config := range configs {
		if due[i] {
			wg.Go(func() {
				results[i].records, results[i].err = fetchAndParse(ctx, s.opts.Client, config.url, s.opts.MaxBytes, config.parse)
			})
		}
	}
	wg.Wait()

	at := s.opts.Now()
	for i, result := range results {
		if !due[i] {
			continue
		}
		if result.err == nil && len(result.records) == 0 && (i == primaryFeed || len(previous[i].records) > 0) {
			result.err = errors.New("dataset has no usable mappings")
		}
		if result.err != nil {
			next[i].fail(at, result.err)
		} else {
			next[i] = feedState{records: result.records, lastSuccess: at, lastAttempt: at, retryAt: at.Add(s.opts.TTL)}
		}
	}

	var idx *index
	if !next[primaryFeed].lastSuccess.IsZero() && feedsChanged(due, next) {
		idx = indexFromFeeds(next)
		if due[primaryFeed] && next[primaryFeed].err == nil &&
			(!hasMappings(idx) || (hasMappings(oldIndex) && !hasPrimaryMappings(idx))) {
			next[primaryFeed] = previous[primaryFeed]
			next[primaryFeed].fail(at, errors.New("dataset has no usable primary mappings"))
			idx = nil
			if !next[primaryFeed].lastSuccess.IsZero() && feedsChanged(due, next) {
				idx = indexFromFeeds(next)
			}
		}
		if idx != nil && !hasMappings(idx) {
			idx = nil
			for i := range next {
				if due[i] && next[i].err == nil {
					next[i] = previous[i]
					next[i].fail(at, errors.New("dataset refresh would remove all mappings"))
				}
			}
		}
	}
	for i, state := range next {
		if due[i] && state.err != nil {
			s.opts.Logger.Warn("anime id mapping refresh failed", "source", feedNames[i], "err", state.err)
		}
		// A legacy combined snapshot has no source provenance. Keep it until
		// each configured source has supplied a usable standalone snapshot.
		if legacy && configs[i].url != "" && state.lastSuccess.IsZero() {
			idx = nil
		}
	}
	return next, idx
}

func feedsChanged(due [feedCount]bool, states [feedCount]feedState) bool {
	for i, state := range states {
		if due[i] && state.err == nil {
			return true
		}
	}
	return false
}

func indexFromFeeds(feeds [feedCount]feedState) *index {
	// The merge enriches primary and XML records in place. Every refresh
	// starts from the original contributions, even when only one feed changed.
	copyRecords := func(records []*rawRecord) []*rawRecord {
		out := make([]*rawRecord, 0, len(records))
		for _, rec := range records {
			copy := *rec
			copy.ids = maps.Clone(rec.ids)
			out = append(out, &copy)
		}
		return out
	}
	idx := buildIndex(copyRecords(feeds[primaryFeed].records), copyRecords(feeds[xmlFeed].records), feeds[offlineFeed].records)
	idx.asOf = feeds[primaryFeed].lastSuccess
	for _, feed := range feeds {
		if len(feed.records) > 0 && feed.lastSuccess.Before(idx.asOf) {
			idx.asOf = feed.lastSuccess
		}
	}
	idx.buildTitleIDs()
	return idx
}

func hasMappings(idx *index) bool {
	return idx != nil && len(idx.shows)+len(idx.movies)+len(idx.tvdbShows)+len(idx.imdbMovies) > 0
}

func hasPrimaryMappings(idx *index) bool {
	for entries := range maps.Values(idx.shows) {
		for _, e := range entries {
			if e.Fribb {
				return true
			}
		}
	}
	for _, entriesByID := range []map[int64][]entry{idx.movies, idx.tvdbShows} {
		for _, entries := range entriesByID {
			for _, e := range entries {
				if e.Fribb {
					return true
				}
			}
		}
	}
	for _, entries := range idx.imdbMovies {
		for _, e := range entries {
			if e.Fribb {
				return true
			}
		}
	}
	return false
}
