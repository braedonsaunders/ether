// Package itemtotal keeps the exact totals of the lists apps ask for.
package itemtotal

import (
	"cmp"
	"context"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/flight"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	// patience is how long a list waits for its exact total. An app that
	// believes the first number never asks for the titles behind it, so one slow
	// first page is the smaller harm.
	patience = 3 * time.Second
	// places is how many counts run at once that somebody waits for, and how many
	// more behind the pages.
	places = 2
	// rest is the least time between two counts of a list whose library
	// keeps changing, as in a sync. One that took long rests restTimes as long.
	rest      = 15 * time.Second
	restTimes = 10
	limit     = 2 * time.Minute
)

// Kept holds the exact totals of lists that have no maintained one. A key
// names the filter with the viewer's rules, so changed rules never find an old
// total. state is what the library was when it was counted.
type Kept struct {
	mu     sync.Mutex
	totals *lru.Cache[string, keptTotal]
	reads  flight.Group[string, int]

	waited, behind *semaphore.Weighted

	// Patience and Rest are a test's; 0 is the usual.
	Patience, Rest time.Duration
}

type keptTotal struct {
	total   int
	failed  bool // there is no total: the count didn't end
	state   string
	counted time.Time
	took    time.Duration
}

func (k *Kept) get(key string) (keptTotal, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.totals == nil {
		k.totals = lru.New(lru.Options[string, keptTotal]{MaxEntries: 1024})
		k.waited, k.behind = semaphore.NewWeighted(places), semaphore.NewWeighted(places)
	}
	return k.totals.Get(key)
}

// Exact answers a list whose capped count has reached its limit.
//
// A total counted before the library changed is given at once and counted again
// behind the page; current is false then, and the page itself has to show where
// the list ends. Without any the page waits, unless it is a later one and the list is
// being counted already. One count serves everybody who asks for the same list, and it
// goes on when they have left. ok is false when it isn't there in time.
//
// state is empty for a list that also follows what the viewer watched or marked: its
// kept total counts as one from before a change. key is empty for a list that can't
// be named: it is counted for its first page alone.
func (k *Kept) Exact(ctx context.Context, key, state string, first bool, count func(context.Context) (int, error)) (total int, current, ok bool) {
	if core.ItemTotalTold(ctx) {
		return 0, false, false
	}
	kept, found := k.get(key)
	patience := cmp.Or(k.Patience, patience)
	if key == "" {
		if !first {
			return 0, false, false
		}
		ctx, cancel := context.WithTimeout(ctx, patience)
		defer cancel()
		total, err := count(ctx)
		return total, true, err == nil
	}
	if found && !kept.failed && state != "" && kept.state == state {
		return kept.total, true, true
	}
	read := func(waited bool) func(context.Context) (int, error) {
		return func(ctx context.Context) (int, error) {
			ctx, cancel := context.WithTimeout(ctx, limit)
			defer cancel()
			leave, err := k.enter(ctx, waited, patience)
			if err != nil {
				return 0, err
			}
			defer leave()
			begun := time.Now()
			total, err := count(ctx)
			now := keptTotal{total: total, state: state, counted: time.Now(), took: time.Since(begun)}
			if err != nil {
				now.total, now.state, now.failed = kept.total, kept.state, !found || kept.failed
			}
			k.mu.Lock()
			k.totals.Add(key, now)
			k.mu.Unlock()
			return total, err
		}
	}
	rests := cmp.Or(k.Rest, max(rest, restTimes*kept.took))
	defer func() {
		if !current || !ok {
			// A finished answer that is kept must not go on telling this number when
			// there is a newer one, or when the next page would count again.
			responseexpiry.From(ctx).Depend(responseexpiry.Checks{func(context.Context) bool {
				last, _ := k.get(key)
				return last.counted.Equal(kept.counted) && (last.counted.IsZero() || time.Since(last.counted) <= rests)
			}})
		}
	}()
	// The count outlives the request, so it must not use what the request holds.
	base := store.WithoutCatalogueRead(context.WithoutCancel(ctx))
	if found {
		if time.Since(kept.counted) > rests && !k.reads.Has(key) {
			gone, leave := context.WithCancel(base)
			go leave()
			_, _ = k.reads.DoDetached(gone, key, read(false))
		}
		return kept.total, false, !kept.failed
	}
	if !first && k.reads.Has(key) {
		return 0, false, false
	}
	wait, cancel := context.WithTimeout(base, patience)
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	total, err := k.reads.DoDetached(wait, key, read(true))
	return total, err == nil, err == nil
}

// enter takes a place for a count. One that somebody waits for never stands behind those
// that run behind the pages, and joins them when nobody waits for it any more.
func (k *Kept) enter(ctx context.Context, waited bool, patience time.Duration) (leave func(), err error) {
	place := k.behind
	if waited {
		place = k.waited
	}
	if err := place.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	var mu sync.Mutex
	left := !waited
	timer := time.AfterFunc(patience, func() {
		mu.Lock()
		defer mu.Unlock()
		if !left && k.behind.TryAcquire(1) {
			place.Release(1)
			place = k.behind
		}
	})
	return func() {
		timer.Stop()
		mu.Lock()
		defer mu.Unlock()
		left = true
		place.Release(1)
	}, nil
}
