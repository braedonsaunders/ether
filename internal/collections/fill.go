package collections

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/textclip"
)

// A list can bring thousands of titles that the catalogue doesn't have yet. Several of
// them at once wait for each other in the database: on PostgreSQL three lists of 5,000
// new series all ran into their limit with nothing to show. So one is stored after the
// other, waiting for its turn doesn't count, and what was not finished is tried again.
const largeList = 256

var (
	// fillLimit is how long a list may store nothing before it is given up.
	fillLimit = 2 * time.Minute
	// fillRests are the rests after the first, second, ... failure; the last one stays.
	fillRests = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}
)

// fillReported is the failure from which on the owner is told of a list that has never
// been filled.
const fillReported = 3

// listFill is how far a list is, and when it is tried again.
type listFill struct {
	spec          string
	running       int
	stored, total int
	failures      int
	next          time.Time
	reason        string
}

// FillEvent tells that a list which has never been filled keeps failing, or is filled now
// or gone.
type FillEvent struct {
	CollectionID, Name, Reason string
	Failing                    bool
}

// WithOnFill observes lists that can't be filled.
func WithOnFill(fn func(FillEvent)) Option {
	return func(s *Service) { s.onFill = fn }
}

func (s *Service) tellFill(ev FillEvent) {
	if s.onFill != nil {
		s.onFill(ev)
	}
}

type listFillKey struct{}

// fillLocked returns what is known of a row's filling, for these members only (buildKey).
func (s *Service) fillLocked(id int64, spec string) *listFill {
	f := s.fills[id]
	if f == nil || f.spec != spec {
		f = &listFill{spec: spec}
		if s.fills == nil {
			s.fills = make(map[int64]*listFill)
		}
		s.fills[id] = f
	}
	return f
}

// filling says that row's list is being filled, until the returned func is called.
func (s *Service) filling(row *specRow) (*listFill, func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.fillLocked(row.id, row.buildKey().spec)
	f.running++
	return f, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if f.running--; f.running == 0 && f.failures == 0 && s.fills[row.id] == f {
			delete(s.fills, row.id)
		}
	}
}

// withinLimit runs a build of row until it has stored nothing for its limit.
func (s *Service) withinLimit(ctx context.Context, row *specRow, build func(context.Context) (*memberSet, error)) (*memberSet, error) {
	f, filled := s.filling(row)
	defer filled()
	s.mu.Lock()
	f.stored, f.total = 0, 0
	s.mu.Unlock()
	ctx, ended := s.runBuild(ctx, row)
	defer ended()
	ctx, cancel := core.WithProgressLimit(context.WithValue(ctx, listFillKey{}, f), evaluationBudget(row.spec), func(n int) {
		s.mu.Lock()
		f.stored += n
		s.mu.Unlock()
	})
	defer cancel()
	ms, err := build(ctx)
	if err != nil && errors.Is(context.Cause(ctx), errBuildSuperseded) {
		return nil, errBuildSuperseded
	}
	if err != nil && errors.Is(context.Cause(ctx), core.ErrNoProgress) {
		err = fmt.Errorf("nothing could be stored for %g minutes%w", evaluationBudget(row.spec).Minutes(), silent{core.ErrNoProgress})
	}
	return ms, err
}

// silent wraps an error that the text before it says already.
type silent struct{ error }

func (silent) Error() string   { return "" }
func (s silent) Unwrap() error { return s.error }

// storeInTurn stores a list's new titles, a large one only while no other is being
// stored.
func (s *Service) storeInTurn(ctx context.Context, n int, store func() error) error {
	if f, ok := ctx.Value(listFillKey{}).(*listFill); ok {
		s.mu.Lock()
		f.total += n
		s.mu.Unlock()
	}
	if n < largeList {
		return store()
	}
	resume := core.PauseProgress(ctx)
	select {
	case s.storeTurn <- struct{}{}:
	case <-ctx.Done():
		return context.Cause(ctx)
	}
	resume()
	defer func() { <-s.storeTurn }()
	return store()
}

// noteFill records how a build ended. Add-on lists and those that are stored in part have
// rests of their own (recordRefresh).
func (s *Service) noteFill(row *specRow, err error) {
	if err == nil {
		s.mu.Lock()
		delete(s.fills, row.id)
		s.mu.Unlock()
		if row.lastBuilt.IsZero() {
			s.tellFill(FillEvent{CollectionID: row.publicID(), Name: row.spec.Name})
		}
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, errBuildSuperseded) || row.partialBuild || pluginAddonID(row.spec) != "" {
		return
	}
	s.mu.Lock()
	f := s.fillLocked(row.id, row.buildKey().spec)
	f.failures++
	rest := fillRests[min(f.failures, len(fillRests))-1]
	f.next = s.now().Add(rest)
	f.reason = textclip.Bytes(logredact.String(err.Error()), 300)
	ev := FillEvent{CollectionID: row.publicID(), Name: row.spec.Name, Reason: f.reason, Failing: true}
	failures := f.failures
	s.mu.Unlock()
	if !row.lastBuilt.IsZero() {
		return // what it had is shown, and the refresh pass comes back to it
	}
	s.log.Warn("collections: a list could not be filled", "collection", row.spec.Name, "failures", failures, "next", rest, "err", err)
	if failures >= fillReported {
		s.tellFill(ev)
	}
	time.AfterFunc(rest, func() { s.fillAgain(row.id, row.buildKey().spec, failures) })
}

// fillWaiting is when a list that failed is tried again, while it rests.
func (s *Service) fillWaiting(row *specRow) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.fills[row.id]
	if f == nil || f.spec != row.buildKey().spec || f.failures == 0 {
		return time.Time{}, false
	}
	return f.next, s.now().Before(f.next)
}

// fillAgain tries a list that has never been filled once more. After a restart the
// refresh pass begins with it, and the rests begin anew.
func (s *Service) fillAgain(id int64, spec string, failures int) {
	s.background.Start(func(ctx context.Context) {
		row, err := s.rowByID(ctx, idString(id))
		if err != nil || row.buildKey().spec != spec || !row.lastBuilt.IsZero() {
			return
		}
		s.mu.Lock()
		f := s.fills[id]
		still := f != nil && f.spec == spec && f.failures == failures && f.running == 0
		s.mu.Unlock()
		if !still {
			return // tried since, or being tried
		}
		_, _ = s.build(standBack(store.WithSQLiteWriterTurn(ctx)), row)
	})
}

// withFill adds what its page says of a list that has never been filled, or that is being
// built for the rules it got.
func (s *Service) withFill(row *specRow, v core.CollectionSpec) core.CollectionSpec {
	if row.buildHash != "" && !row.lastBuilt.IsZero() {
		return v
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.fills[row.id]
	if f == nil || f.spec != row.buildKey().spec || f.running == 0 && (f.failures == 0 || !row.lastBuilt.IsZero()) {
		return v
	}
	v.Fill = &core.CollectionFill{Running: f.running > 0, Stored: min(f.stored, f.total), Total: f.total, Reason: f.reason}
	if f.running == 0 {
		next := f.next.UTC()
		v.Fill.NextAt = &next
	}
	return v
}
