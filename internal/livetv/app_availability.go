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
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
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
	work    chan func()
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
	inputs, err := reqmemo.Do(ctx, fmt.Sprintf("livetv-app-revision:%p", s), func() (appAvailabilityInputs, error) {
		var in appAvailabilityInputs
		// The cheap existence probe detects the first channel committed by a peer.
		in.available = s.hasChannels.Load() || s.enabled(ctx)
		if !in.available {
			return in, ctx.Err()
		}
		err := s.o.DB.QueryRowContext(ctx, `SELECT c.generation, v.generation
			FROM livetv_channel_epoch c CROSS JOIN viewer_policy_generation v WHERE c.id=1 AND v.id=1`).
			Scan(&in.revision.lineup, &in.revision.policy)
		return in, err
	})
	if !inputs.available {
		return appAvailability{}, nil, err
	}
	if err != nil {
		return appAvailability{visible: true}, nil, err
	}
	revision := inputs.revision
	cache := &s.appAvailability
	cache.mu.Lock()
	defer cache.mu.Unlock()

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
	if entry.check == nil && time.Since(entry.checked) >= appAvailabilityAge {
		viewer := *u
		check := &appAvailabilityCheck{done: make(chan struct{})}
		select {
		case cache.work <- func() { s.updateAppAvailability(key, entry, check, &viewer) }:
			entry.check = check
			cache.entries[key] = entry
		default:
			return entry.availability, nil, core.ErrPreparing
		}
	}
	return entry.availability, entry.check, nil
}

func (s *Service) updateAppAvailability(key appAudience, entry *appAvailabilityEntry, check *appAvailabilityCheck, u *core.User) {
	ctx, cancel := context.WithTimeout(core.WithLiveApp(s.appAvailabilityContext, key.app), 10*time.Second)
	defer cancel()
	ctx, policy, err := s.withPolicy(ctx, u)
	var homeIDs []string
	var homeReady bool
	var homePartial bool
	if err == nil && !policy.Disabled {
		now := s.o.Now()
		homeCtx := core.WithHomeWorkPending(ctx, func() { homePartial = true })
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
		liveRows, liveHistory, _ = s.rankLiveHome(ctx, u, channels, s.o.Now())
		if len(liveRows) > 0 {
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
	cache := &s.appAvailability
	cache.mu.Lock()
	defer cache.mu.Unlock()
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
		entry.availability.homeReady = !homePartial
		entry.availability.homeIDs = homeIDs
		entry.availability.homeRevision = ""
		if len(homeIDs) > 0 {
			sum := sha256.Sum256([]byte(strings.Join(homeIDs, "\x00")))
			entry.availability.homeRevision = hex.EncodeToString(sum[:])
			entry.availability.visible = true
		}
	}
	if homePartial {
		entry.checked = time.Time{}
	} else if err == nil || homeReady {
		entry.checked = time.Now()
	}
}

func (s *Service) runAppAvailability() {
	defer close(s.appAvailabilityDone)
	for s.appAvailabilityContext.Err() == nil {
		select {
		case <-s.appAvailabilityContext.Done():
			return
		case work := <-s.appAvailability.work:
			work()
		}
	}
}
