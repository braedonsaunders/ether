package livetv

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	appAvailabilityLimit = 256
	appAvailabilityAge   = 30 * time.Second
)

type appAudience struct {
	app, rating string
	user        int64
	owner       bool
}

type appAvailabilityRevision struct {
	lineup, policy int64
}

type appAvailabilityInputs struct {
	revision  appAvailabilityRevision
	available bool
}

type appAvailabilityEntry struct {
	revision     appAvailabilityRevision
	check        *appAvailabilityCheck
	checked      time.Time
	availability appAvailability
	// guideWait marks a selection whose last check met a Live TV guide that
	// was still warming. It is checked again once a guide is published after
	// guideSeen, not on every read.
	guideWait bool
	guideSeen uint64
}

type appAvailabilityCheck struct {
	done chan struct{}
	err  error
}

type appAvailability struct {
	visible          bool
	archiveDays      int
	homeIDs          []string
	homeRevision     string
	homeReady        bool
	liveRows         map[string][]homeAiring
	liveHistory      bool
	liveRowsRevision string
}

type appAvailabilityCache struct {
	mu      sync.Mutex
	entries map[appAudience]*appAvailabilityEntry
	// queue holds checks for the worker, in the order requests found them
	// due. It never refuses one: each entry has at most one check, and the
	// entries are capped at appAvailabilityLimit, so it stays that small.
	queue []func()
	wake  chan struct{} // capacity 1: the worker has queued checks
	// active counts checks queued or running, for AppAvailabilityIdle.
	active lifecycle.Activity
	// guidesWarmed counts published guide snapshots: the event a selection
	// waiting on a warming guide is checked again on.
	guidesWarmed atomic.Uint64
}

// noteGuideWarmed records that a guide finished warming. A Home selection
// that was waiting on a guide is checked again on its next read.
func (s *Service) noteGuideWarmed() {
	s.appAvailability.guidesWarmed.Add(1)
	// Home built while this guide was warming reported it as pending.
	core.HomeWorkSettled()
}

// AppAvailability uses the same channel selection as the guide. A bounded
// background worker updates the per-app, per-viewer flag. Requests only read
// the revision row and cached flag. A server with channels is advertised
// while the first check for this revision is pending.
func (s *Service) AppAvailability(ctx context.Context, u *core.User) (bool, int) {
	a := s.appAvailabilityFor(ctx, u)
	return a.visible, a.archiveDays
}

const homeChannelLimit = 51 // Home snapshot cap of 50 plus continuation probe.

// HomeOnNow rechecks current admission and airings for the bounded selection
// prepared by the availability worker. The request never builds a lineup.
func (s *Service) HomeOnNow(ctx context.Context, u *core.User, now, until time.Time, limit int) ([]Channel, []Programme, error) {
	snapshot, err := s.homeAvailability(ctx, u)
	if err != nil {
		return nil, nil, err
	}
	ids := snapshot.homeIDs
	return s.OnNowForIDs(ctx, u, now, until, ids[:min(max(limit, 0), len(ids))])
}

// HomeOnNowRevision invalidates persisted Home rows when the worker publishes
// a new selection. A cold or invalidated selection has an empty revision.
func (s *Service) HomeOnNowRevision(ctx context.Context, u *core.User) string {
	return s.appAvailabilityFor(ctx, u).homeRevision
}

// LiveHomeRevision changes when ranked membership or the viewer's stars change.
func (s *Service) LiveHomeRevision(ctx context.Context, u *core.User) string {
	snapshot := s.appAvailabilityFor(ctx, u)
	ids, _ := s.favoriteHomeIDs(ctx, u)
	sums := sha256.Sum256([]byte(strings.Join(ids, "\x00")))
	return snapshot.liveRowsRevision + hex.EncodeToString(sums[:])
}

func (s *Service) appAvailabilityFor(ctx context.Context, u *core.User) appAvailability {
	value, _ := s.cachedAppAvailability(ctx, u)
	return value
}

func (s *Service) homeAvailability(ctx context.Context, u *core.User) (appAvailability, error) {
	value, err := s.cachedAppAvailability(ctx, u)
	if err == nil && value.visible && !value.homeReady && core.LiveApp(ctx) == "plex" && core.HomeWorkObserved(ctx) {
		// Plex reads the Live TV revision before building its shelves. The
		// availability worker can finish during the rest of that build, while
		// the request still holds the pending result from the revision read.
		inputs, readErr := s.appAvailabilityInputs(ctx)
		if readErr == nil {
			cache := &s.appAvailability
			cache.mu.Lock()
			if entry := cache.entries[availabilityAudience(ctx, u)]; entry != nil && entry.revision == inputs.revision {
				value = entry.availability
			}
			cache.mu.Unlock()
		}
	}
	if errors.Is(err, core.ErrPreparing) || err == nil && value.visible && !value.homeReady {
		core.ReportHomeWorkPending(ctx)
		return value, nil
	}
	return value, err
}

func (s *Service) cachedAppAvailability(ctx context.Context, u *core.User) (appAvailability, error) {
	if u == nil {
		return appAvailability{}, nil
	}
	key := availabilityAudience(ctx, u)
	return reqmemo.Do(ctx, fmt.Sprintf("livetv-app:%+v", key), func() (appAvailability, error) {
		value, _, err := s.readAppAvailability(ctx, u, key)
		return value, err
	})
}

func availabilityAudience(ctx context.Context, u *core.User) appAudience {
	return appAudience{app: core.LiveApp(ctx), user: u.ID, owner: u.IsOwner, rating: u.MaxContentRating}
}

// WaitForAppAvailability joins the background check for the current app and
// viewer. Request handlers use AppAvailability to read without waiting.
func (s *Service) WaitForAppAvailability(ctx context.Context, u *core.User) error {
	if u == nil {
		return nil
	}
	key := availabilityAudience(ctx, u)
	for {
		_, check, err := s.readAppAvailability(ctx, u, key)
		if check == nil || err != nil {
			return err
		}
		select {
		case <-check.done:
			if check.err != nil && !errors.Is(check.err, core.ErrPreparing) {
				return check.err
			}
		case <-ctx.Done():
			return ctx.Err()
		case <-s.appAvailabilityDone:
			return context.Canceled
		}
	}
}

func (s *Service) readAppAvailability(ctx context.Context, u *core.User, key appAudience) (appAvailability, *appAvailabilityCheck, error) {
	inputs, err := s.appAvailabilityInputs(ctx)
	if !inputs.available {
		return appAvailability{}, nil, err
	}
	if err != nil {
		return appAvailability{visible: true}, nil, err
	}
	cache := &s.appAvailability
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return s.readAppAvailabilityLocked(u, key, inputs.revision, func(work appAvailabilityWork) {
		cache.enqueueLocked(func() { s.runAvailabilityCheck(ctx, work, nil) })
	})
}

func (s *Service) appAvailabilityInputs(ctx context.Context) (appAvailabilityInputs, error) {
	return reqmemo.Do(ctx, fmt.Sprintf("livetv-app-revision:%p", s), func() (appAvailabilityInputs, error) {
		var in appAvailabilityInputs
		// The cheap existence probe detects the first channel committed by a peer.
		in.available = s.Enabled()
		if !in.available {
			return in, ctx.Err()
		}
		err := s.o.DB.QueryRowContext(ctx, `SELECT c.generation, v.generation
			FROM livetv_channel_epoch c CROSS JOIN viewer_policy_generation v WHERE c.id=1 AND v.id=1`).
			Scan(&in.revision.lineup, &in.revision.policy)
		return in, err
	})
}

type appAvailabilityWork struct {
	key    appAudience
	entry  *appAvailabilityEntry
	check  *appAvailabilityCheck
	viewer core.User
	cold   bool
}

// readAppAvailabilityLocked registers the same per-audience check for a single
// reader or a managed user page. The caller holds the availability lock.
func (s *Service) readAppAvailabilityLocked(u *core.User, key appAudience, revision appAvailabilityRevision, enqueue func(appAvailabilityWork)) (appAvailability, *appAvailabilityCheck, error) {
	cache := &s.appAvailability

	// The worker takes this same lock for its last dequeue. A read that
	// raced cancellation must not leave work behind after that point.
	if err := s.appAvailabilityContext.Err(); err != nil {
		return appAvailability{}, nil, err
	}
	entry := cache.entries[key]
	if entry == nil || entry.revision != revision {
		if entry != nil && entry.check != nil {
			return appAvailability{visible: true}, entry.check, nil
		}
		if len(cache.entries) >= appAvailabilityLimit && entry == nil {
			for oldKey, old := range cache.entries {
				if old.check == nil {
					delete(cache.entries, oldKey)
					break
				}
			}
			if len(cache.entries) >= appAvailabilityLimit {
				return appAvailability{visible: true}, nil, core.ErrPreparing
			}
		}
		entry = &appAvailabilityEntry{revision: revision, availability: appAvailability{visible: true}}
	}
	// A selection waiting on a warming guide is checked again when a guide
	// is published, never on every read: each check that lands moves the
	// Home revision a request is still building against.
	due := time.Since(entry.checked) >= appAvailabilityAge ||
		entry.guideWait && cache.guidesWarmed.Load() != entry.guideSeen
	if entry.check == nil && due {
		check := &appAvailabilityCheck{done: make(chan struct{})}
		// The check runs on the availability worker, but the request that
		// found it due started it: its statements are that request's.
		cache.active.Add()
		cold := entry.checked.IsZero() && !entry.availability.homeReady
		enqueue(appAvailabilityWork{key: key, entry: entry, check: check, viewer: *u, cold: cold})
		entry.check = check
		cache.entries[key] = entry
	}
	return entry.availability, entry.check, nil
}

func (s *Service) runAvailabilityCheck(requester context.Context, work appAvailabilityWork, batch *appAvailabilityBatch) {
	cache := &s.appAvailability
	defer cache.active.Done()
	if err := s.waitForAvailabilityCheck(work.cold); err != nil {
		cache.mu.Lock()
		work.entry.check = nil
		work.check.err = err
		close(work.check.done)
		cache.mu.Unlock()
		return
	}
	s.updateAppAvailability(requester, work.key, work.entry, work.check, &work.viewer, batch)
}

func (s *Service) waitForAvailabilityCheck(cold bool) error {
	ctx := s.appAvailabilityContext
	if cold && s.o.WaitForCatalogueIdle != nil {
		return s.o.WaitForCatalogueIdle(ctx)
	}
	return ctx.Err()
}

// enqueueLocked hands a check to the worker; the caller holds c.mu.
func (c *appAvailabilityCache) enqueueLocked(work func()) {
	c.queue = append(c.queue, work)
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *appAvailabilityCache) enqueue(work func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.enqueueLocked(work)
}

// next takes the oldest queued check, or nil when none is queued.
func (c *appAvailabilityCache) next() func() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.queue) == 0 {
		return nil
	}
	work := c.queue[0]
	c.queue[0] = nil
	c.queue = c.queue[1:]
	if len(c.queue) == 0 {
		c.queue = nil
	}
	return work
}

func (s *Service) updateAppAvailability(requester context.Context, key appAudience, entry *appAvailabilityEntry, check *appAvailabilityCheck, u *core.User, batch *appAvailabilityBatch) {
	base := store.CarryQueryStats(perftrace.WithOrigin(s.appAvailabilityContext, availabilityOrigin), requester)
	ctx, cancel := context.WithTimeout(core.WithLiveApp(base, key.app), 10*time.Second)
	defer cancel()
	if batch != nil {
		ctx = context.WithValue(ctx, appAvailabilityBatchKey{}, batch)
	}
	// A guide published while this check runs may not be in its result.
	warmed := s.appAvailability.guidesWarmed.Load()
	ctx, policy, err := s.withPolicy(ctx, u)
	var homeIDs []string
	var homeReady bool
	var homePartial, livePartial atomic.Bool
	if err == nil && !policy.Disabled {
		now := s.availabilityNow(ctx)
		homeCtx := core.WithHomeWorkPending(ctx, func() { homePartial.Store(true) })
		home, _, homeErr := s.OnNowN(homeCtx, u, now, now.Add(24*time.Hour), homeChannelLimit)
		homeReady = homeErr == nil
		for _, c := range home {
			homeIDs = append(homeIDs, c.ID)
		}
	}

	var channels []Channel
	if err == nil && !policy.Disabled {
		channels, err = s.AllowedChannels(ctx, u)
	}
	var liveRows map[string][]homeAiring
	var liveHistory bool
	var liveRevision string
	if err == nil && !policy.Disabled && len(channels) > 0 {
		// Ranking warms cold virtual guides too. Rows ranked without them
		// are as incomplete as an On Now selection still waiting on a guide.
		liveCtx := core.WithHomeWorkPending(ctx, func() { livePartial.Store(true) })
		liveRows, liveHistory, _ = s.rankLiveHome(liveCtx, u, channels, s.availabilityNow(ctx))
		if len(liveRows) > 0 && !livePartial.Load() {
			hash := sha256.New()
			fmt.Fprintln(hash, liveHistory)
			for _, kind := range slices.Sorted(maps.Keys(liveRows)) {
				fmt.Fprintln(hash, kind)
				for _, airing := range liveRows[kind] {
					fmt.Fprintln(hash, airing.channel, airing.start.UnixMilli())
				}
			}
			liveRevision = hex.EncodeToString(hash.Sum(nil))
		}
	}
	var archiveDays int
	for _, channel := range channels {
		archiveDays = max(archiveDays, channel.ArchiveDays())
	}
	// A check that met a warming guide publishes what it found, but Home
	// built from it reports pending work and is never kept. Its revisions
	// stay at the cold (empty) value until a check completes, so they move
	// once when the guides are warm, not each time one more guide lands
	// under a request that is still building Home.
	partial := homePartial.Load() || livePartial.Load()
	cache := &s.appAvailability
	// Home built before this check reported it as pending work. Once the
	// result is published, that Home can be built from it.
	var settled bool
	defer func() {
		if settled {
			core.HomeWorkSettled()
		}
	}()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	settled = entry.guideWait || entry.checked.IsZero()
	published := entry.availability
	entry.check = nil
	check.err = err
	defer close(check.done)
	if err == nil {
		entry.availability.visible = len(channels) > 0
		entry.availability.archiveDays = archiveDays
		entry.availability.liveRows = liveRows
		entry.availability.liveHistory = liveHistory
		entry.availability.liveRowsRevision = liveRevision
	}
	if homeReady {
		entry.availability.homeReady = !partial
		entry.availability.homeIDs = homeIDs
		entry.availability.homeRevision = ""
		if len(homeIDs) > 0 {
			if !partial {
				sum := sha256.Sum256([]byte(strings.Join(homeIDs, "\x00")))
				entry.availability.homeRevision = hex.EncodeToString(sum[:])
			}
			entry.availability.visible = true
		}
	}
	entry.guideWait = partial
	entry.guideSeen = warmed
	if entry.guideWait || err == nil || homeReady {
		entry.checked = time.Now()
	}
	// Any check that changes what Home reads also settles it: a Home visit
	// built from the previous selection reported it as pending, and is
	// otherwise reused against the revision this check just moved.
	settled = settled || homeInputsChanged(published, entry.availability)
}

func homeInputsChanged(before, after appAvailability) bool {
	return before.visible != after.visible || before.homeReady != after.homeReady ||
		before.homeRevision != after.homeRevision || before.liveRowsRevision != after.liveRowsRevision
}

// AppAvailabilityIdle returns nil when no availability check is queued or
// running, or a signal closed when the last one finishes.
func (s *Service) AppAvailabilityIdle() <-chan struct{} {
	if s == nil {
		return nil
	}
	return s.appAvailability.active.Idle()
}

// ExpireAppAvailability makes every viewer's availability due for a check
// on its next read, as if appAvailabilityAge had passed. The performance
// harness calls it so a measured request finds the same state at every
// scale, however long its setup took.
func (s *Service) ExpireAppAvailability() {
	if s == nil {
		return
	}
	cache := &s.appAvailability
	cache.mu.Lock()
	for _, entry := range cache.entries {
		entry.checked = time.Time{}
	}
	cache.mu.Unlock()
}

func (s *Service) runAppAvailability() {
	defer close(s.appAvailabilityDone)
	for {
		stopping := false
		select {
		case <-s.appAvailabilityContext.Done():
			stopping = true
		case <-s.appAvailability.wake:
		}
		// Even if cancellation wins the select, each queued check must
		// signal its waiters and balance its activity count before exit.
		for work := s.appAvailability.next(); work != nil; work = s.appAvailability.next() {
			work()
		}
		if stopping {
			return
		}
	}
}
