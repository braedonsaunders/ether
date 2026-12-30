package livetv

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
	"golang.org/x/sync/semaphore"
)

const (
	virtualGuideRefreshEvery = 30 * time.Second
	virtualGuideRefreshLimit = time.Minute
	virtualGuideIdleWindow   = 15 * time.Minute
	// guideAnswerWait is how long a guide that somebody looks at waits for own
	// channels that have no schedule yet.
	guideAnswerWait = 3 * time.Second
)

// errVirtualGuidePreparing marks cold virtual or personal guide snapshots as a
// transient preparation state while keeping core.ErrNotAvailable compatibility.
var errVirtualGuidePreparing = &core.PreparingError{RetryAfter: 2 * time.Second, Err: core.ErrNotAvailable}

type virtualGuideSnapshot struct {
	recipe               string
	built                time.Time
	revision             uint64
	epoch                int64
	channel              Channel
	playbackChannel      Channel
	from, until          time.Time
	raw, playback, guide *compactProgrammes
}

type virtualGuideFlight struct {
	done chan struct{}
	err  error
	// The guide state the flight builds for. A caller joins it only if that
	// state is at least as new as its own (see startChannelPrep).
	epoch    int64
	revision uint64
	// wanted closes when somebody waits for the flight (see want). prior is
	// the flight that has to end before this one starts.
	wanted     chan struct{}
	wantedOnce sync.Once
	prior      *virtualGuideFlight
	// ahead says that the flight began for somebody who may come. It stands back for the
	// people who wait for a page, until it is missing on one of them (miss).
	ahead  bool
	missed atomic.Bool
}

// guideStandsBack is how long a guide made ahead stands back at most.
const guideStandsBack = 30 * time.Second

// miss lets the flight, and the ones before it, begin: a page lacks this channel.
func (f *virtualGuideFlight) miss() {
	for ; f != nil; f = f.prior {
		f.missed.Store(true)
	}
}

// missGuides does so for all guides: a Home waits for the channels that a check made ahead
// is working out.
func (s *Service) missGuides() {
	s.virtualGuide.mu.RLock()
	defer s.virtualGuide.mu.RUnlock()
	for _, f := range s.virtualGuide.inflight {
		f.miss()
	}
}

// standBack waits before a guide made ahead takes a place, while people wait for a page.
func (s *Service) standBack(ctx context.Context, f *virtualGuideFlight) error {
	if !f.ahead {
		return ctx.Err()
	}
	return store.GiveWay(store.WithClientWaiting(ctx, f.missed.Load), s.o.DB, guideStandsBack)
}

// want lets the flight, and the ones before it, use the places kept for people.
func (f *virtualGuideFlight) want() {
	f.miss()
	for ; f != nil && f.wanted != nil; f = f.prior {
		f.wantedOnce.Do(func() { close(f.wanted) })
	}
}

type virtualGuideCache struct {
	mu             sync.RWMutex
	build          snapshotLoadGate
	epoch          int64
	revision       uint64
	lastDemand     time.Time
	ratingBounds   *scheduleRatingBounds
	channelDemand  map[string]time.Time
	timelineDemand map[string]time.Time
	timeline       map[string]*virtualGuideSnapshot
	entries        map[string]*virtualGuideSnapshot
	inflight       map[string]*virtualGuideFlight
	prepOnce       sync.Once
	prepSem        chan struct{}
	peopleSem      chan struct{}
	wake           chan struct{}
	builds         atomic.Int64 // snapshot builds, for idle-cost checks
}

// snapshotLoadGate serializes builds without making a canceled snapshot read
// wait for the current builder to finish.
type snapshotLoadGate struct {
	once sync.Once
	gate *semaphore.Weighted
}

func (g *snapshotLoadGate) acquire(ctx context.Context) error {
	g.once.Do(func() { g.gate = semaphore.NewWeighted(1) })
	return g.gate.Acquire(ctx, 1)
}

func (g *snapshotLoadGate) release() { g.gate.Release(1) }

// Guides are made two at a time. A channel that somebody waits for doesn't stand
// behind those two, which can be held up: it may also take one of four places that
// background work never gets. A channel takes one place, however many people wait.
const (
	guidePrepPlaces   = 2
	guidePeoplePlaces = 4
)

func (s *Service) initPrepPlaces() {
	s.virtualGuide.prepOnce.Do(func() {
		s.virtualGuide.prepSem = make(chan struct{}, guidePrepPlaces)
		s.virtualGuide.peopleSem = make(chan struct{}, guidePeoplePlaces)
	})
}

// acquirePrepSlot waits for a place. Once wanted is closed, one of the places for
// people will do as well.
func (s *Service) acquirePrepSlot(ctx context.Context, wanted <-chan struct{}) (func(), error) {
	s.initPrepPlaces()
	shared, people := s.virtualGuide.prepSem, s.virtualGuide.peopleSem
	select {
	case shared <- struct{}{}:
		return func() { <-shared }, nil
	case <-wanted:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case shared <- struct{}{}:
		return func() { <-shared }, nil
	case people <- struct{}{}:
		return func() { <-people }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type backgroundGuideKey struct{}

// ForBackgroundGuide marks work that nobody waits for. A guide it asks for keeps
// to the places for background work.
func ForBackgroundGuide(ctx context.Context) context.Context {
	return context.WithValue(ctx, backgroundGuideKey{}, true)
}

// IsBackgroundGuide tells whether ctx is marked so.
func IsBackgroundGuide(ctx context.Context) bool {
	return ctx.Value(backgroundGuideKey{}) != nil
}

func (s *Service) waitVirtualGuideInflight() {
	s.personalMu.Lock()
	plans := slices.Collect(maps.Values(s.personalPlans))
	s.personalMu.Unlock()
	for _, p := range plans {
		<-p.done
	}
	for {
		s.virtualGuide.mu.RLock()
		var flight *virtualGuideFlight
		for _, cur := range s.virtualGuide.inflight {
			flight = cur
			break
		}
		s.virtualGuide.mu.RUnlock()
		if flight == nil {
			return
		}
		<-flight.done
	}
}

func (s *Service) hasLiveActivity() bool {
	s.mu.Lock()
	activeSessions := s.activeSessionCountLocked() > 0
	s.mu.Unlock()
	if activeSessions {
		return true
	}
	return s.broadcasts.hasActive()
}

func (s *Service) virtualGuideActive(now time.Time) bool {
	if s.hasLiveActivity() {
		return true
	}
	s.virtualGuide.mu.RLock()
	last := s.virtualGuide.lastDemand
	s.virtualGuide.mu.RUnlock()
	return !last.IsZero() && now.Sub(last) < virtualGuideIdleWindow
}

// demandedVirtualChannels filters the live worker's lineup to channels a
// viewer requested recently. Offline builds can still compile a whole lineup.
func (s *Service) demandedVirtualChannels(channels []Channel, now time.Time, timeline bool) []Channel {
	demanded := s.demandedChannelIDs(now, timeline)
	var requested []Channel
	for _, c := range channels {
		if demanded[c.ID] && c.Enabled {
			requested = append(requested, c)
		}
	}
	return requested
}

// demandedChannelIDs is the set of channels viewers asked the guide worker
// for within the idle window, or are watching (timeline excepted).
func (s *Service) demandedChannelIDs(now time.Time, timeline bool) map[string]bool {
	var watching map[string]bool
	if !timeline {
		watching = s.activeWatchedChannels()
	}
	s.virtualGuide.mu.Lock()
	defer s.virtualGuide.mu.Unlock()
	demand := s.virtualGuide.channelDemand
	if timeline {
		demand = s.virtualGuide.timelineDemand
	}
	ids := make(map[string]bool, len(demand)+len(watching))
	for id, last := range demand {
		if now.Sub(last) >= virtualGuideIdleWindow {
			delete(demand, id)
			continue
		}
		ids[id] = true
	}
	for id, ok := range watching {
		if ok {
			ids[id] = true
		}
	}
	return ids
}

// demandedChannels reads, by ID, the enabled channels viewers asked the
// guide worker for, in lineup order. A demand-driven refresh never decodes
// the whole lineup: that snapshot is loaded by the requests that list it,
// so a viewer's request never depends on whether this worker got there
// first.
func (s *Service) demandedChannels(ctx context.Context, now time.Time, timeline bool) ([]Channel, error) {
	ids := slices.Sorted(maps.Keys(s.demandedChannelIDs(now, timeline)))
	if len(ids) == 0 {
		return nil, nil
	}
	byID, err := s.ownChannels(ctx, ids, make(map[string]Channel, len(ids)))
	if err != nil {
		return nil, err
	}
	out := make([]Channel, 0, len(byID))
	for _, id := range ids {
		if c, ok := byID[id]; ok && c.Enabled {
			out = append(out, c)
		}
	}
	sortChannels(out)
	return out, nil
}

func (s *Service) noteVirtualGuideDemand(id string, timeline bool) {
	now := s.o.Now()
	s.virtualGuide.mu.Lock()
	last := s.virtualGuide.channelDemand[id]
	wakeGuide := last.IsZero() || now.Sub(last) >= virtualGuideIdleWindow
	s.virtualGuide.lastDemand = now
	if s.virtualGuide.channelDemand == nil {
		s.virtualGuide.channelDemand = make(map[string]time.Time)
	}
	s.virtualGuide.channelDemand[id] = now
	if timeline {
		last = s.virtualGuide.timelineDemand[id]
		wakeGuide = wakeGuide || last.IsZero() || now.Sub(last) >= virtualGuideIdleWindow
		if s.virtualGuide.timelineDemand == nil {
			s.virtualGuide.timelineDemand = make(map[string]time.Time)
		}
		s.virtualGuide.timelineDemand[id] = now
	}
	s.virtualGuide.mu.Unlock()
	if wakeGuide {
		s.wakeVirtualGuide()
		s.wakePersonalLoop()
	}
}

// noteLineupDemand is noteVirtualGuideDemand for all own channels of cs at once. The
// guide worker takes away the guides that nobody asked for: if it woke after the first
// of them, the others' could be gone before this reader came to them. So a reader says
// what it reads before it looks which guides are there.
func (s *Service) noteLineupDemand(cs []Channel) {
	now, wake := s.o.Now(), false
	s.virtualGuide.mu.Lock()
	if s.virtualGuide.channelDemand == nil {
		s.virtualGuide.channelDemand = make(map[string]time.Time)
	}
	for _, c := range cs {
		if c.Kind == "virtual" && c.Enabled {
			last := s.virtualGuide.channelDemand[c.ID]
			wake = wake || last.IsZero() || now.Sub(last) >= virtualGuideIdleWindow
			s.virtualGuide.channelDemand[c.ID], s.virtualGuide.lastDemand = now, now
		}
	}
	s.virtualGuide.mu.Unlock()
	if wake {
		s.wakeVirtualGuide()
		s.wakePersonalLoop()
	}
}

// withGuides are those of cs whose guide is there and up to date.
func (s *Service) withGuides(cs []Channel, epoch int64) (out []Channel) {
	s.virtualGuide.mu.RLock()
	defer s.virtualGuide.mu.RUnlock()
	for _, c := range cs {
		if e := s.virtualGuide.entries[c.ID]; e != nil && e.epoch == epoch && e.revision == s.virtualGuide.revision {
			out = append(out, c)
		}
	}
	return out
}

func (s *Service) evictIdleVirtualGuide(now time.Time) bool {
	if s.hasLiveActivity() {
		return false
	}
	s.virtualGuide.mu.Lock()
	if !s.virtualGuide.lastDemand.IsZero() && now.Sub(s.virtualGuide.lastDemand) < virtualGuideIdleWindow {
		s.virtualGuide.mu.Unlock()
		return false
	}
	evicted := !s.virtualGuide.lastDemand.IsZero()
	if evicted {
		s.virtualGuide.entries = nil
		s.virtualGuide.timeline = nil
		s.virtualGuide.lastDemand = time.Time{}
		s.virtualGuide.channelDemand = nil
		s.virtualGuide.timelineDemand = nil
	}
	s.virtualGuide.mu.Unlock()
	if evicted {
		s.searchVirtualMu.Lock()
		s.searchVirtualSnapshots = nil
		s.searchVirtualMu.Unlock()
	}
	return true
}

func (s *Service) wakeVirtualGuide() {
	if s.virtualGuide.wake != nil {
		select {
		case s.virtualGuide.wake <- struct{}{}:
		default:
		}
	}
}

func (s *Service) virtualGuideLoop() {
	defer s.wg.Done()
	timer := s.newTimer(virtualGuideRefreshEvery)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	defer timer.Stop()
	for {
		now := s.o.Now()
		if !s.virtualGuideActive(now) {
			s.evictIdleVirtualGuide(now)
			select {
			case <-s.serviceContext().Done():
				return
			case <-s.virtualGuide.wake:
				continue
			}
		}
		s.runGuideRefresh(s.serviceContext(), "guide", s.refreshDemandedVirtualGuide)
		s.virtualGuide.mu.RLock()
		hasTimelineDemand := len(s.virtualGuide.timelineDemand) > 0
		s.virtualGuide.mu.RUnlock()
		if hasTimelineDemand {
			s.runGuideRefresh(s.serviceContext(), "timeline", s.refreshDemandedTimelineGuide)
		}
		timer.Reset(virtualGuideRefreshEvery)
		select {
		case <-s.serviceContext().Done():
			return
		case <-timer.C:
		case <-s.virtualGuide.wake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
	}
}

func (s *Service) runGuideRefresh(parent context.Context, snapshot string, refresh func(context.Context) error) {
	ctx, cancel := context.WithTimeout(parent, virtualGuideRefreshLimit)
	defer cancel()
	context.AfterFunc(ctx, func() {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			s.o.Logger.Warn("Live TV snapshot refresh timed out", "snapshot", snapshot, "limit", virtualGuideRefreshLimit)
		}
	})
	if err := refresh(ctx); err != nil && ctx.Err() == nil {
		if errors.Is(err, context.DeadlineExceeded) {
			s.o.Logger.Warn("Live TV snapshot refresh timed out", "snapshot", snapshot, "error", err)
		} else {
			s.o.Logger.Debug("Live TV snapshot refresh failed", "snapshot", snapshot, "error", err)
		}
	}
}

func (s *Service) publishVirtualGuideEntry(ctx context.Context, id string, epoch int64, entry *virtualGuideSnapshot) {
	published := *entry
	published.epoch = epoch
	s.virtualGuide.mu.Lock()
	if s.virtualGuide.entries == nil {
		s.virtualGuide.entries = map[string]*virtualGuideSnapshot{}
	}
	if epoch > s.virtualGuide.epoch {
		s.virtualGuide.epoch = epoch
	}
	if prior := s.virtualGuide.entries[id]; prior != nil && (prior.epoch > epoch || prior.epoch == epoch && prior.revision > published.revision) {
		// A build for an older guide state finished after a newer one: the
		// newer snapshot stays.
		s.virtualGuide.mu.Unlock()
		return
	}
	s.virtualGuide.entries[id] = &published
	s.virtualGuide.mu.Unlock()
	s.noteGuideWarmed(id) // its search index is no part of a Home
	if err := s.indexVirtualSearchSnapshot(ctx, id, &published); err != nil && ctx.Err() == nil {
		s.o.Logger.Warn("virtual guide search index failed", "channel", id, "error", err)
	}
}

// startChannelPrep starts the flight for a channel's guide, or returns the one there is. One
// that stands back begins once somebody asks who doesn't ask ahead.
func (s *Service) startChannelPrep(c Channel, epoch int64, revision uint64, now time.Time, compiled *guideCompileCache, ahead bool) *virtualGuideFlight {
	lifetime := s.serviceContext()
	s.virtualGuide.mu.Lock()
	prior := s.virtualGuide.inflight[c.ID]
	if !ahead {
		prior.miss()
	}
	if prior != nil && (prior.epoch > epoch || prior.epoch == epoch && prior.revision >= revision) {
		s.virtualGuide.mu.Unlock()
		return prior
	}
	// A prep already running for an older guide state cannot satisfy this
	// one (an invalidation came after it started): build again after it.
	if lifetime == nil || lifetime.Err() != nil || !s.hasChannels.Load() {
		s.virtualGuide.mu.Unlock()
		f := &virtualGuideFlight{done: make(chan struct{}), err: context.Canceled}
		close(f.done)
		return f
	}
	if s.virtualGuide.inflight == nil {
		s.virtualGuide.inflight = map[string]*virtualGuideFlight{}
	}
	f := &virtualGuideFlight{done: make(chan struct{}), epoch: epoch, revision: revision, wanted: make(chan struct{}), prior: prior, ahead: ahead}
	s.virtualGuide.inflight[c.ID] = f
	s.virtualGuide.mu.Unlock()

	go func() {
		defer s.guideFlightDone(c.ID, f)
		if prior != nil {
			select {
			case <-prior.done:
			case <-lifetime.Done():
				f.err = lifetime.Err()
				return
			}
		}
		if f.err = s.standBack(lifetime, f); f.err != nil {
			return
		}
		if ahead {
			s.noteVirtualGuideDemand(c.ID, false) // not before: it wakes the worker, who doesn't stand back
		}
		ctx, cancel := context.WithTimeout(lifetime, virtualGuideRefreshLimit)
		defer cancel()
		f.err = s.warmSingleVirtualChannel(ctx, c, epoch, revision, now, compiled, f.wanted)
	}()
	return f
}

// othersWarm reports whether the guide of another channel is being made. Whoever reads
// several channels has all their guides made together.
func (s *Service) othersWarm(channel string) bool {
	s.virtualGuide.mu.RLock()
	defer s.virtualGuide.mu.RUnlock()
	for id, flight := range s.virtualGuide.inflight {
		if id != channel && flight.wanted != nil {
			return true
		}
	}
	return false
}

// guideFlightDone ends a flight. After the last one Home is told at once what is there.
func (s *Service) guideFlightDone(channel string, f *virtualGuideFlight) {
	s.virtualGuide.mu.Lock()
	if s.virtualGuide.inflight[channel] == f {
		delete(s.virtualGuide.inflight, channel)
	}
	close(f.done)
	s.virtualGuide.mu.Unlock()
	if !s.othersWarm(channel) {
		s.ringForGuides()
	}
}

func (s *Service) warmSingleVirtualChannel(ctx context.Context, c Channel, epoch int64, revision uint64, now time.Time, compiled *guideCompileCache, wanted <-chan struct{}) error {
	if !s.WorkAllowed() && s.o.PlacedGuide != nil {
		release, err := s.acquirePrepSlot(ctx, wanted)
		if err != nil {
			return err
		}
		defer release()
		wire, err := s.placedGuide(ctx, c.ID, wanted)
		if err != nil {
			return err
		}
		s.publishVirtualGuideEntry(ctx, c.ID, epoch, wire.cache(c, revision))
		return nil
	}
	s.ensureChannelReels(ctx, c)
	if err := ctx.Err(); err != nil {
		return err
	}
	var err error
	if c.lengths, err = s.channelLengths(ctx, c.ID, epoch); err != nil {
		return err
	}
	if c.Personal == nil {
		if compiled == nil {
			compiled = &guideCompileCache{}
		}
		recipe, reuse := s.virtualGuideFingerprint(c, now, revision, compiled)
		if reuse {
			s.virtualGuide.mu.RLock()
			prior := s.virtualGuide.entries[c.ID]
			s.virtualGuide.mu.RUnlock()
			if prior != nil {
				updated := *prior
				updated.channel = c
				updated.channel.stripPlan = prior.channel.stripPlan
				updated.playbackChannel = refreshSnapshotMetadata(prior.playbackChannel, c)
				s.publishVirtualGuideEntry(ctx, c.ID, epoch, &updated)
				if shareableGuide(c) {
					compiled.remember(recipe, &updated)
				}
				return nil
			}
		}
	}
	release, err := s.acquirePrepSlot(ctx, wanted)
	if err != nil {
		return err
	}
	defer release()

	if c.Personal != nil {
		// Only its place in the lineup: each viewer's plan is made when they look
		// (planPersonal).
		if err := s.backfillPersonalIndex(ctx); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		s.publishVirtualGuideEntry(ctx, c.ID, epoch, &virtualGuideSnapshot{channel: c, revision: revision, built: now})
		return nil
	}

	if compiled == nil {
		compiled = &guideCompileCache{}
	}
	recipe, reuse := s.virtualGuideFingerprint(c, now, revision, compiled)
	if reuse {
		s.virtualGuide.mu.RLock()
		prior := s.virtualGuide.entries[c.ID]
		s.virtualGuide.mu.RUnlock()
		if prior != nil {
			updated := *prior
			updated.channel = c
			updated.channel.stripPlan = prior.channel.stripPlan
			updated.playbackChannel = refreshSnapshotMetadata(prior.playbackChannel, c)
			s.publishVirtualGuideEntry(ctx, c.ID, epoch, &updated)
			if shareableGuide(c) {
				compiled.remember(recipe, &updated)
			}
			return nil
		}
	}
	entry, err := s.buildVirtualGuideSnapshot(ctx, c, now, revision, compiled)
	if err != nil {
		return err
	}
	s.publishVirtualGuideEntry(ctx, c.ID, epoch, entry)
	return nil
}

// placedGuide reads a guide from the server that makes them. If somebody starts to
// wait while that server still counts it as background work, it is told so.
func (s *Service) placedGuide(ctx context.Context, id string, wanted <-chan struct{}) (PlacedGuideSnapshot, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type answer struct {
		wire PlacedGuideSnapshot
		err  error
	}
	answers := make(chan answer, 2)
	ask := func(ctx context.Context) {
		wire, err := s.o.PlacedGuide(ctx, id)
		answers <- answer{wire, err}
	}
	open := 1
	select {
	case <-wanted:
		wanted = nil
		go ask(ctx)
	default:
		go ask(ForBackgroundGuide(ctx))
	}
	for {
		select {
		case got := <-answers:
			if open--; got.err == nil || open == 0 {
				return got.wire, got.err
			}
		case <-wanted:
			wanted = nil
			open++
			go ask(ctx)
		}
	}
}

func (s *Service) refreshDemandedVirtualGuide(ctx context.Context) error {
	return s.buildVirtualGuide(ctx, true)
}

func (s *Service) buildVirtualGuide(ctx context.Context, demandedOnly bool) error {
	if !s.WorkAllowed() {
		return nil
	}
	if err := s.virtualGuide.build.acquire(ctx); err != nil {
		return err
	}
	defer s.virtualGuide.build.release()
	// Every refresh requested before this build has already advanced the
	// revision it stamps (guideRevision).
	revision := s.guideRevision()
	started := time.Now()
	var epoch int64
	if err := s.o.DB.QueryRowContext(ctx, `SELECT generation FROM livetv_channel_epoch WHERE id=1`).Scan(&epoch); err != nil {
		return err
	}
	now := s.o.Now()
	var cs []Channel
	var err error
	if demandedOnly {
		cs, err = s.demandedChannels(ctx, now, false)
	} else {
		cs, _, err = s.channelSnapshot(ctx)
	}
	if err != nil {
		return err
	}
	s.virtualGuide.mu.Lock()
	s.virtualGuide.epoch = epoch
	if s.virtualGuide.entries == nil {
		s.virtualGuide.entries = map[string]*virtualGuideSnapshot{}
	}
	s.virtualGuide.mu.Unlock()
	var seenMu sync.Mutex
	seen := map[string]bool{}
	expected := map[string]bool{}
	compiled := &guideCompileCache{}
	warm := func(c Channel) error {
		// Share the same per-channel flight with a tune arriving during a
		// refresh, rather than building its snapshot twice.
		if s.serviceContext() == nil {
			// Offline callers have no service lifetime for asynchronous prep.
			if err := s.warmSingleVirtualChannel(ctx, c, epoch, revision, now, compiled, nil); err != nil {
				return err
			}
		} else {
			flight := s.startChannelPrep(c, epoch, revision, now, compiled, false)
			select {
			case <-flight.done:
				if flight.err != nil {
					return flight.err
				}
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		seenMu.Lock()
		seen[c.ID] = true
		seenMu.Unlock()
		return nil
	}
	jobs := make(chan Channel, len(cs))
	for _, c := range cs {
		if c.Kind == "virtual" {
			expected[c.ID] = true
			jobs <- c
		}
	}
	close(jobs)
	var workers sync.WaitGroup
	var failureMu sync.Mutex
	var failures []error
	// A slow channel cannot serialize every other channel's first guide, and
	// large lineups cannot launch unbounded schedule/availability work.
	for range min(2, len(expected)) {
		workers.Go(func() {
			for c := range jobs {
				if ctx.Err() != nil {
					return
				}
				if err := warm(c); err != nil {
					failureMu.Lock()
					failures = append(failures, fmt.Errorf("channel %s: %w", c.ID, err))
					failureMu.Unlock()
				}
			}
		})
	}
	workers.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	s.virtualGuide.mu.Lock()
	for id, entry := range s.virtualGuide.entries {
		if !expected[id] && (!demandedOnly || s.virtualGuide.channelDemand[id].IsZero() || entry.epoch != epoch) {
			delete(s.virtualGuide.entries, id)
		}
	}
	s.virtualGuide.mu.Unlock()
	s.o.Logger.Debug("virtual guide snapshots ready", "channels", len(seen), "total", len(expected), "duration", time.Since(started))
	return errors.Join(failures...)
}

// A binary search selects just the requested time range. Request paths never
// expand schedules, gate release availability, or hydrate titles.
func programmeSlice(ps []Programme, from, until time.Time) []Programme {
	first := sort.Search(len(ps), func(i int) bool { return ps[i].End.After(from) })
	last := first + sort.Search(len(ps)-first, func(i int) bool { return !ps[first+i].Start.Before(until) })
	return append([]Programme(nil), ps[first:last]...)
}
func (s *Service) virtualProgrammes(c Channel, from, until time.Time, kind string) []Programme {
	s.virtualGuide.mu.RLock()
	entry := s.virtualGuide.entries[c.ID]
	s.virtualGuide.mu.RUnlock()
	if entry == nil || from.Before(entry.from) || until.After(entry.until) {
		if s.serviceContext() != nil {
			s.noteVirtualGuideDemand(c.ID, false)
		} else {
			s.wakeVirtualGuide()
		}
		return nil
	}
	ps := entry.playback
	if kind == "raw" {
		ps = entry.raw
	}
	if kind == "guide" {
		ps = entry.guide
	}
	out := ps.slice(c.ID, from, until)
	if kind == "guide" {
		s.mu.Lock()
		s.demandReadinessLocked(c.ID, 24*time.Hour)
		s.mu.Unlock()
	}
	return s.readyProgrammes(c, out)
}
func (s *Service) allowedProgramme(ctx context.Context, u *core.User, c Channel, p *Programme) bool {
	if p != nil && p.policyTag != nil {
		return s.allowedOnNow(ctx, u, c, p)
	}
	return s.allowed(ctx, u, c, p)
}

// On Now already loaded its channels. Avoid an extra channel-existence
// query per programme while keeping the same channel and content checks.
func (s *Service) allowedOnNow(ctx context.Context, u *core.User, c Channel, p *Programme) bool {
	if p != nil && p.policyTag != nil {
		tag := p.policyTag
		var lookup func(context.Context, core.RatingKey) (*core.Title, error)
		if tag.catalog {
			lookup = func(context.Context, core.RatingKey) (*core.Title, error) { return tag.title, nil }
		}
		return s.allowedWithLookup(ctx, u, c, p, lookup, false)
	}
	if cached, ok := s.o.Catalog.(interface {
		CachedGet(context.Context, core.RatingKey) (*core.Title, error)
	}); ok {
		return s.allowedWithLookup(ctx, u, c, p, cached.CachedGet, false)
	}
	return s.allowedWithCatalog(ctx, u, c, p)
}

type virtualGuideContextKey struct{}

func entryCoversNow(entry *virtualGuideSnapshot, c Channel, epoch int64, revision uint64, now time.Time) bool {
	if entry == nil || entry.epoch != epoch || entry.revision != revision {
		return false
	}
	if c.Personal == nil && (now.Before(entry.built) || entry.until.Before(now.Add(7*24*time.Hour+time.Hour))) {
		return false
	}
	return true
}

func (s *Service) prepareVirtualChannels(ctx context.Context, missing []Channel, epoch int64, now time.Time) error {
	s.virtualGuide.mu.RLock()
	revision := s.virtualGuide.revision
	s.virtualGuide.mu.RUnlock()
	compiled := &guideCompileCache{}
	flights := make([]*virtualGuideFlight, 0, len(missing))
	for _, c := range missing {
		f := s.startChannelPrep(c, epoch, revision, now, compiled, false)
		if !IsBackgroundGuide(ctx) {
			f.want()
		}
		flights = append(flights, f)
	}

	// Callers here need the schedule itself (guide reads, export, tune), so
	// they wait for the build they depend on, bounded only by their own
	// context, or by guideAnswerWait when the answer may leave channels out
	// (core.WithGuideInTime). Listings and lineup checks never come here: they read the warm
	// snapshots through withWarmVirtual and never wait.
	inTime := core.GuideInTime(ctx)
	var enough <-chan time.Time
	if inTime {
		timer := time.NewTimer(guideAnswerWait)
		defer timer.Stop()
		enough = timer.C
	}
	for _, f := range flights {
		finishWait := perftrace.StartIntentionalWait(ctx)
		select {
		case <-f.done:
			finishWait()
			if f.err != nil && !inTime {
				return errVirtualGuidePreparing
			}
		case <-enough:
			finishWait()
			return errVirtualGuidePreparing
		case <-ctx.Done():
			finishWait()
			return ctx.Err()
		}
	}
	s.virtualGuide.mu.RLock()
	ready := true
	for _, c := range missing {
		if !entryCoversNow(s.virtualGuide.entries[c.ID], c, epoch, s.virtualGuide.revision, now) {
			ready = false
			break
		}
	}
	s.virtualGuide.mu.RUnlock()
	if !ready {
		return errVirtualGuidePreparing
	}
	return nil
}

// withWarmVirtual returns immediately with whichever virtual channel snapshots
// are already warm and starts background warming for any cold ones. Lineups,
// channel listings and Home's "On Now" shelf need at most the current
// programme, so they must never stall or fail while virtual schedules compile.
func (s *Service) withWarmVirtual(ctx context.Context, cs []Channel) (context.Context, map[string]bool, error) {
	hasVirtual := false
	for _, c := range cs {
		if c.Kind == "virtual" && c.Enabled {
			hasVirtual = true
			break
		}
	}
	if !hasVirtual {
		return ctx, nil, nil
	}
	epoch, checked := ctx.Value(virtualGuideContextKey{}).(int64)
	if !checked {
		if err := s.o.DB.QueryRowContext(ctx, `SELECT generation FROM livetv_channel_epoch WHERE id=1`).Scan(&epoch); err != nil {
			return ctx, nil, err
		}
	}
	now, ahead := s.o.Now(), nobodyThere(ctx)
	if s.serviceContext() != nil {
		s.evictIdleVirtualGuide(now)
		if ahead {
			// Nobody has asked yet: only guides that are there stay.
			s.noteLineupDemand(s.withGuides(cs, epoch))
		} else {
			s.noteLineupDemand(cs)
		}
	}
	s.virtualGuide.mu.RLock()
	revision := s.virtualGuide.revision
	ready := make(map[string]bool)
	var missing []Channel
	for _, c := range cs {
		if c.Kind != "virtual" || !c.Enabled {
			continue
		}
		entry := s.virtualGuide.entries[c.ID]
		ok := entry != nil && entry.epoch == epoch && entry.revision == revision
		if s.serviceContext() != nil {
			ok = entryCoversNow(entry, c, epoch, revision, now)
		}
		if ok {
			ready[c.ID] = true
		} else {
			missing = append(missing, c)
		}
	}
	s.virtualGuide.mu.RUnlock()
	if len(missing) > 0 {
		core.ReportHomeWorkPending(ctx)
	}
	if s.serviceContext() != nil {
		compiled := &guideCompileCache{}
		for _, c := range missing {
			s.startChannelPrep(c, epoch, revision, now, compiled, ahead)
		}
	} else if len(missing) > 0 {
		s.wakeVirtualGuide()
	}
	return context.WithValue(ctx, virtualGuideContextKey{}, epoch), ready, nil
}

func (s *Service) withVirtualGuide(ctx context.Context, cs []Channel) (context.Context, error) {
	s.virtualGuide.mu.RLock()
	hasVirtual := len(s.virtualGuide.entries) > 0
	s.virtualGuide.mu.RUnlock()
	needed := len(cs) == 0 && hasVirtual
	for _, c := range cs {
		if c.Kind == "virtual" && c.Enabled {
			needed = true
			break
		}
	}
	if !needed {
		return ctx, nil
	}
	epoch, checked := ctx.Value(virtualGuideContextKey{}).(int64)
	if !checked {
		if err := store.ScanRead(ctx, store.CatalogueReader(ctx, s.o.DB), `SELECT generation FROM livetv_channel_epoch WHERE id=1`, nil, &epoch); err != nil {
			return ctx, err
		}
	}
	now := s.o.Now()
	if s.serviceContext() != nil {
		s.evictIdleVirtualGuide(now)
		s.noteLineupDemand(cs)
	}
	s.virtualGuide.mu.RLock()
	var missing []Channel
	ready := len(cs) > 0 || s.virtualGuide.epoch == epoch
	for _, c := range cs {
		if c.Kind == "virtual" && c.Enabled {
			entry := s.virtualGuide.entries[c.ID]
			ok := entry != nil && entry.epoch == epoch && entry.revision == s.virtualGuide.revision
			if s.serviceContext() != nil {
				ok = entryCoversNow(entry, c, epoch, s.virtualGuide.revision, now)
			}
			if !ok {
				ready = false
				missing = append(missing, c)
			}
		}
	}
	s.virtualGuide.mu.RUnlock()
	if s.serviceContext() != nil {
		if !ready && len(missing) > 0 {
			if err := s.prepareVirtualChannels(ctx, missing, epoch, now); err != nil && (!core.GuideInTime(ctx) || ctx.Err() != nil) {
				return ctx, err
			}
			ready = true
		}
	}
	if !ready {
		s.wakeVirtualGuide()
		return ctx, errVirtualGuidePreparing
	}
	// Reuse the epoch query within this request, but always check each requested
	// channel: one warm channel cannot grant readiness to a cold neighbour.
	return context.WithValue(ctx, virtualGuideContextKey{}, epoch), nil
}

// showableGuides are the own channels whose schedule a guide in time can show:
// the current one, or the one before it while a new one is being made. A viewer
// with an age limit gets only the current one, because a rating may be what
// changed.
func (s *Service) showableGuides(ctx context.Context, u *core.User, cs []Channel) (map[string]bool, error) {
	_, pol, err := s.withPolicy(ctx, u)
	if err != nil {
		return nil, err
	}
	epoch, _ := ctx.Value(virtualGuideContextKey{}).(int64)
	limited, now := pol.ratingLimit(u) != nil, s.o.Now()
	out := make(map[string]bool)
	s.virtualGuide.mu.RLock()
	defer s.virtualGuide.mu.RUnlock()
	for _, c := range cs {
		entry := s.virtualGuide.entries[c.ID]
		if c.Kind == "virtual" && entry != nil && (!limited || entryCoversNow(entry, c, epoch, s.virtualGuide.revision, now)) {
			out[c.ID] = true
		}
	}
	return out, nil
}

// refreshVirtualGuideIfWarm updates snapshots when warm or actively demanded,
// and otherwise refreshes only the lightweight decoded channel cache.
func (s *Service) refreshVirtualGuideIfWarm(ctx context.Context) error {
	s.virtualGuide.mu.RLock()
	warm := len(s.virtualGuide.entries) > 0
	s.virtualGuide.mu.RUnlock()
	if (s.serviceContext() == nil && !warm) || (s.serviceContext() != nil && !s.virtualGuideActive(s.o.Now())) {
		_, _, err := s.channelSnapshot(ctx)
		return err
	}
	return s.buildVirtualGuide(ctx, s.serviceContext() != nil)
}

// refreshGuideAfterSave brings the guide up to date with a change that is saved already.
// What fails here is no fault of that change, often another channel's title, and the
// guide worker is told to try it again at once, also when whoever saved has gone: the
// owner must not hear that nothing was saved.
func (s *Service) refreshGuideAfterSave(ctx context.Context) {
	if err := s.refreshVirtualGuideIfWarm(ctx); err != nil {
		s.logger().Warn("live tv guide not refreshed after a change", "error", err)
		s.wakeVirtualGuide()
	}
}

// RequestGuideRefresh marks the snapshots stale at once and leaves the
// rebuild to the demand-driven guide worker. Config saves can use it without
// waiting for catalogue I/O or an in-progress guide build. A cold, idle guide
// stays cold. The invalidation is not left to the worker: a build that ran
// before the worker woke would read the change and then be marked stale by it.
func (s *Service) RequestGuideRefresh() {
	s.invalidateGuide()
	s.wakeVirtualGuide()
}

// guideRevision is the snapshot revision a build stamps. RequestGuideRefresh
// advances it before it returns, so a build that reads it here has applied
// every refresh requested before it, and no refresh requested before it can
// advance it later and mark the build's snapshots stale.
func (s *Service) guideRevision() uint64 {
	s.virtualGuide.mu.Lock()
	defer s.virtualGuide.mu.Unlock()
	return s.virtualGuide.revision
}

func (s *Service) invalidateGuide() (warm bool) {
	s.virtualGuide.mu.Lock()
	defer s.virtualGuide.mu.Unlock()
	s.virtualGuide.revision++
	return len(s.virtualGuide.entries) > 0
}

// RefreshGuide invalidates snapshots and waits for a warm or actively
// demanded guide to rebuild. Viewer reads never call this method.
func (s *Service) RefreshGuide(ctx context.Context) error {
	ctx, done, err := s.admitWork(ctx)
	if err != nil {
		return err
	}
	defer done()
	if !s.Enabled() {
		return ctx.Err()
	}
	warm := s.invalidateGuide()
	if s.recorder != nil {
		s.recorder.Replan()
	}
	if (s.serviceContext() == nil && !warm) || (s.serviceContext() != nil && !s.virtualGuideActive(s.o.Now())) {
		return nil
	}
	return s.buildVirtualGuide(ctx, s.serviceContext() != nil)
}

// SnapshotView selects an existing immutable representation. All Programme
// fields (including source/block provenance) survive the time-indexed read.
type SnapshotView string

const (
	SnapshotRaw      SnapshotView = "raw"
	SnapshotPlayback SnapshotView = "playback"
	SnapshotGuide    SnapshotView = "guide"
	SnapshotTimeline SnapshotView = "timeline"
)

func (s *Service) ProgrammesSnapshot(ctx context.Context, u *core.User, id string, from, until time.Time, view SnapshotView) ([]Programme, error) {
	if !s.Enabled() {
		return nil, core.ErrNotAvailable
	}
	if !until.After(from) || until.Sub(from) > 8*24*time.Hour {
		return nil, fmt.Errorf("invalid snapshot window")
	}
	if view != SnapshotRaw && view != SnapshotPlayback && view != SnapshotGuide && view != SnapshotTimeline {
		return nil, fmt.Errorf("invalid snapshot view")
	}
	ctx, _, err := s.withPolicy(ctx, u)
	if err != nil {
		return nil, err
	}
	if s.serviceContext() != nil {
		s.evictIdleVirtualGuide(s.o.Now())
	}
	s.virtualGuide.mu.RLock()
	entry := s.virtualGuide.entries[id]
	epoch, revision := s.virtualGuide.epoch, s.virtualGuide.revision
	s.virtualGuide.mu.RUnlock()
	requested := entry != nil
	if entry == nil && s.serviceContext() != nil {
		if ch, chErr := s.Channel(ctx, id); chErr == nil && ch.Kind == "virtual" && ch.Enabled {
			requested = true
			if nextCtx, prepErr := s.withVirtualGuide(ctx, []Channel{ch}); prepErr == nil {
				ctx = nextCtx
				s.virtualGuide.mu.RLock()
				entry = s.virtualGuide.entries[id]
				epoch, revision = s.virtualGuide.epoch, s.virtualGuide.revision
				s.virtualGuide.mu.RUnlock()
			}
		}
	}
	extendedTimeline := false
	if view == SnapshotTimeline && entry != nil && entry.channel.Personal == nil && (from.Before(entry.from) || until.After(entry.until)) {
		extendedTimeline = true
		s.virtualGuide.mu.RLock()
		entry = s.virtualGuide.timeline[id]
		epoch, revision = s.virtualGuide.epoch, s.virtualGuide.revision
		s.virtualGuide.mu.RUnlock()
	}
	if entry == nil || (view == SnapshotTimeline && (entry.epoch != epoch || entry.revision != revision)) {
		if s.serviceContext() != nil && requested {
			s.noteVirtualGuideDemand(id, extendedTimeline || view == SnapshotTimeline)
		} else if s.serviceContext() == nil {
			s.wakeVirtualGuide()
		}
		return nil, errVirtualGuidePreparing
	}
	c := s.personalChannel(ctx, entry.channel, u)
	ctx, err = s.withVirtualGuide(ctx, []Channel{c})
	if err != nil {
		return nil, err
	}
	if !extendedTimeline {
		s.virtualGuide.mu.RLock()
		if latest := s.virtualGuide.entries[id]; latest != nil {
			entry = latest
		}
		s.virtualGuide.mu.RUnlock()
	}
	var ps []Programme
	if c.Personal != nil {
		ps, err = s.personalProgrammes(ctx, c, u, from, until)
	} else {
		if from.Before(entry.from) || until.After(entry.until) {
			if s.serviceContext() != nil && view == SnapshotTimeline {
				s.noteVirtualGuideDemand(id, true)
			}
			return nil, errVirtualGuidePreparing
		}
		if view == SnapshotTimeline {
			ps = entry.playback.timelineSlice(c, from, until)
		} else {
			ps = s.virtualProgrammes(c, from, until, string(view))
		}
	}
	if err != nil {
		return nil, err
	}
	out := make([]Programme, 0, len(ps))
	for _, p := range ps {
		if s.allowedProgramme(ctx, u, c, &p) {
			out = append(out, p)
		}
	}
	return out, nil
}

func (s *Service) checkVirtualWindow(c Channel, from, until time.Time) error {
	if c.Kind != "virtual" || c.Personal != nil || !c.Enabled {
		return nil
	}
	s.virtualGuide.mu.RLock()
	entry := s.virtualGuide.entries[c.ID]
	s.virtualGuide.mu.RUnlock()
	if entry == nil || from.Before(entry.from) || until.After(entry.until) {
		if s.serviceContext() != nil {
			s.noteVirtualGuideDemand(c.ID, false)
		} else {
			s.wakeVirtualGuide()
		}
		return errVirtualGuidePreparing
	}
	return nil
}

// The frame planner reuses background availability gating too; polling its
// upcoming window must not turn a large recipe into a continuous SQL sweep.
func (s *Service) plannedChannel(c Channel) Channel {
	s.virtualGuide.mu.RLock()
	entry := s.virtualGuide.entries[c.ID]
	s.virtualGuide.mu.RUnlock()
	if entry != nil && entry.channel.Personal == nil {
		return entry.playbackChannel
	}
	return c
}

func sameProgrammeStorage(a, b []Programme) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}

func refreshSnapshotMetadata(playback, current Channel) Channel {
	playback.ID = current.ID
	playback.Name = current.Name
	playback.Number = current.Number
	playback.Logo = current.Logo
	playback.LogoMatched = current.LogoMatched
	playback.CustomLogo = current.CustomLogo
	playback.Favorite = current.Favorite
	playback.Enabled = current.Enabled
	playback.Private = current.Private
	playback.PINLocked = current.PINLocked
	playback.PINLockedTitles = current.PINLockedTitles
	playback.Group = current.Group
	playback.CustomGroup = current.CustomGroup
	playback.Health = current.Health
	return playback
}

// virtualGuideTitleFacts reads the facts used by the guide's content policy.
func (s *Service) virtualGuideTitleFacts(ctx context.Context, schedules ...[]Programme) (map[core.RatingKey]*core.Title, error) {
	if s.o.Catalog == nil {
		return nil, nil
	}
	var keys []core.RatingKey
	seen := make(map[core.RatingKey]bool)
	for _, schedule := range schedules {
		for _, p := range schedule {
			key := p.Item.Key
			if key != 0 && !seen[key] {
				keys = append(keys, key)
				seen[key] = true
			}
		}
	}
	facts := make(map[core.RatingKey]*core.Title, len(keys))
	lookup := s.o.Catalog.Get
	if cached, ok := s.o.Catalog.(interface {
		CachedGet(context.Context, core.RatingKey) (*core.Title, error)
		CachedGetMany(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error)
	}); ok {
		// A cold guide must not wait for a network refresh for each stored
		// programme. Batch the normal case, then check misses individually
		// because CachedGet also handles aliases and individually pinned titles.
		lookup = cached.CachedGet
		const batchSize = 400
		for start := 0; start < len(keys); start += batchSize {
			batch, err := cached.CachedGetMany(ctx, keys[start:min(start+batchSize, len(keys))])
			if err != nil {
				return nil, err
			}
			for key, title := range batch {
				facts[key] = &title
			}
		}
	}
	for _, key := range keys {
		if facts[key] != nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		title, err := lookup(ctx, key)
		if err != nil && store.IsTemporary(err) {
			return nil, err // not an answer: the guide made last stays
		}
		if err == nil && title != nil {
			copy := *title
			facts[key] = &copy
		}
	}
	return facts, ctx.Err()
}

// buildVirtualGuideSnapshot compiles one channel without publishing it. A pass
// shares its thread-safe cache across workers, so identical recipes expand once.
func (s *Service) buildVirtualGuideSnapshot(ctx context.Context, c Channel, now time.Time, revision uint64, compiled *guideCompileCache) (*virtualGuideSnapshot, error) {
	return s.buildVirtualSnapshot(ctx, c, now, revision, compiled, false)
}

func (s *Service) buildVirtualSnapshot(ctx context.Context, c Channel, now time.Time, revision uint64, compiled *guideCompileCache, timeline bool) (*virtualGuideSnapshot, error) {
	if compiled == nil {
		compiled = &guideCompileCache{}
	}
	recipe := compiled.fingerprint(s, c, revision, now)
	build := func() (*virtualGuideSnapshot, error) {
		s.virtualGuide.builds.Add(1)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		from, until := now.Add(-24*time.Hour), now.Add(8*24*time.Hour+time.Hour)
		if timeline {
			until = now.Add(28*24*time.Hour + time.Hour)
		}
		gated := s.guideChannel(ctx, c)
		// Attaching immutable plans should not affect the decision to share
		// the raw and graphics render.
		hasGraphics := !reflect.DeepEqual(c, gated)
		start, end, insert := guideScheduleBounds(gated, from, until)
		var err error
		if timeline || hasGraphics {
			gated, err = s.channelStripPlan(ctx, gated, start, end, true)
			if err != nil {
				return nil, err
			}
		}
		if !timeline {
			c, err = s.channelStripPlan(ctx, c, from, until, true)
			if err != nil {
				return nil, err
			}
		}
		if !timeline && !hasGraphics {
			gated = c
		}
		entry := &virtualGuideSnapshot{channel: c, playbackChannel: gated, recipe: recipe, built: now, from: from, until: until, revision: revision}
		rawChannel := c
		if timeline {
			rawChannel = gated
		}
		// Both schedules put the same titles in order. The kept channels must not
		// hold on to what is only needed while they are made.
		memo := &scheduleMemo{}
		rawChannel.memo = memo
		raw := Schedule(rawChannel, from, until)
		playback, guide := raw, raw
		if !timeline && hasGraphics {
			onAir := gated
			onAir.memo = memo
			rundown := Schedule(onAir, start, end)
			playback = rundown
			if !start.Equal(from) || !end.Equal(until) {
				playback = programmeSlice(rundown, from, until)
			}
			guide = projectGuide(rundown, gated, from, until, insert)
		}
		type tagIdentity struct {
			key                        core.RatingKey
			rating, enforcement, slate string
		}
		tags := map[tagIdentity]*broadcastPolicyTag{}
		facts, err := s.virtualGuideTitleFacts(ctx, raw, playback, guide)
		if err != nil {
			return nil, err
		}
		for _, ps := range [][]Programme{raw, playback, guide} {
			for i := range ps {
				p := ps[i]
				if p.Item.EnforcementRating == "" && facts[p.Item.Key] != nil {
					t := facts[p.Item.Key]
					p.Item.EnforcementRating = contentrating.EffectiveEnforcement(t.EnforcementRating, t.ContentRating, t.Adult, t.Keywords)
					ps[i].Item.EnforcementRating = p.Item.EnforcementRating
				}
				identity := tagIdentity{p.Item.Key, p.Item.Rating, p.Item.EnforcementRating, p.Item.Slate}
				if tags[identity] == nil {
					tags[identity] = &broadcastPolicyTag{programme: Programme{Item: Item{Key: p.Item.Key, Rating: p.Item.Rating, EnforcementRating: p.Item.EnforcementRating, Slate: p.Item.Slate}}, title: facts[p.Item.Key], catalog: s.o.Catalog != nil}
				}
				ps[i].policyTag = tags[identity]
			}
		}
		items := &compactItemTable{}
		entry.raw = compactProgrammeSlice(c.ID, raw, items)
		entry.playback = entry.raw
		if !sameProgrammeStorage(raw, playback) {
			entry.playback = compactProgrammeSlice(c.ID, playback, items)
		}
		entry.guide = entry.playback
		if !sameProgrammeStorage(playback, guide) {
			entry.guide = compactProgrammeSlice(c.ID, guide, items)
		}
		items.index = nil
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return entry, nil
	}
	if !shareableGuide(c) {
		return build()
	}
	shared, err := compiled.build(ctx, recipe, build)
	if err != nil {
		return nil, err
	}
	if shared.channel.ID == c.ID {
		return shared, nil
	}
	entry := *shared
	entry.channel = c
	entry.channel.stripPlan = shared.channel.stripPlan
	entry.playbackChannel = refreshSnapshotMetadata(shared.playbackChannel, c)
	return &entry, nil
}

// virtualGuideFingerprint makes the skip decision before a build is admitted.
// The stored fingerprint belongs to the immutable snapshot, not lineup epoch.
func (s *Service) virtualGuideFingerprint(c Channel, now time.Time, revision uint64, compiled *guideCompileCache) (string, bool) {
	recipe := compiled.fingerprint(s, c, revision, now)
	s.virtualGuide.mu.RLock()
	prior := s.virtualGuide.entries[c.ID]
	s.virtualGuide.mu.RUnlock()
	return recipe, prior != nil && prior.recipe == recipe && !now.Before(prior.built) && !prior.until.Before(now.Add(8*24*time.Hour))
}

func shareableGuide(c Channel) bool {
	if c.Personal != nil || c.Look != nil || len(c.Clock) > 0 {
		return false
	}
	for _, b := range c.Blocks {
		if b.Breaks != nil {
			return false
		}
	}
	for _, p := range c.Pins {
		if p.Breaks != nil {
			return false
		}
	}
	return true
}
