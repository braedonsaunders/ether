package aiolib

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/nzb"
)

const (
	// DefaultInteractiveReserve is the fraction of each indexer's daily API
	// limit held back strictly for interactive / play-time searches (20%).
	DefaultInteractiveReserve = 0.20

	// DefaultIndexerDailyCap is the fallback daily API limit used when an
	// indexer does not configure or report a cap.
	DefaultIndexerDailyCap = 100

	// DefaultMaxCandidates is the maximum number of ranked candidates fetched
	// and validated per queue job before marking the job failed.
	DefaultMaxCandidates = 5

	// DefaultMaxAttempts is the retry cap for transient errors before a job
	// transitions to failed.
	DefaultMaxAttempts = 3

	// DefaultPollInterval is how often Run polls validation_queue when idle.
	DefaultPollInterval = 5 * time.Second

	// DefaultRetryDelay is the backoff applied on transient job errors.
	DefaultRetryDelay = 5 * time.Minute

	// DefaultStaleTimeout is how long a running job may sit untouched before
	// startup recovery moves it back to queued.
	DefaultStaleTimeout = 15 * time.Minute

	// DefaultInitialRecheckInterval is the initial next_check_at offset for a
	// newly validated release (stage 0 -> 1 day).
	DefaultInitialRecheckInterval = 24 * time.Hour

	// DefaultCandidateTimeout is the default QueueWorkerOptions.CandidateTimeout.
	DefaultCandidateTimeout = 5 * time.Minute

	// DefaultHostBusyDeferDelay is how long a job waits when an indexer's
	// per-host limiter refuses a call. No attempt is consumed.
	DefaultHostBusyDeferDelay = 15 * time.Second
)

// ReasonPriority returns the numeric priority rank of a validation_queue
// reason (lower values run first):
// manual (0) > decay_replace (1) > aired (2) > initial (3) > recheck (4).
func ReasonPriority(reason string) int {
	switch reason {
	case ReasonManual:
		return 0
	case ReasonDecayReplace:
		return 1
	case ReasonAired:
		return 2
	case ReasonInitial:
		return 3
	case ReasonRecheck:
		return 4
	default:
		return 5
	}
}

// ClaimNextPrioritized atomically claims the highest-priority runnable queued
// job (not_before <= now), ordering by manual > decay_replace > aired >
// initial > recheck, then not_before, then id. Returns ErrNotFound when no
// runnable job is available.
func (s *Store) ClaimNextPrioritized(ctx context.Context) (QueueItem, error) {
	now := s.unix()
	for i := 0; i < 5; i++ {
		var id int64
		err := s.db.QueryRowContext(ctx, `SELECT id FROM validation_queue
WHERE state=? AND not_before<=?
ORDER BY CASE reason
	WHEN ? THEN 0
	WHEN ? THEN 1
	WHEN ? THEN 2
	WHEN ? THEN 3
	WHEN ? THEN 4
	ELSE 5
END, not_before, id
LIMIT 1`,
			QueueQueued, now,
			ReasonManual, ReasonDecayReplace, ReasonAired, ReasonInitial, ReasonRecheck,
		).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return QueueItem{}, ErrNotFound
		}
		if err != nil {
			return QueueItem{}, err
		}
		res, err := s.db.ExecContext(ctx,
			`UPDATE validation_queue SET state=?, attempts=attempts+1, updated_at=? WHERE id=? AND state=?`,
			QueueRunning, now, id, QueueQueued)
		if err != nil {
			return QueueItem{}, err
		}
		if n, err := res.RowsAffected(); err != nil {
			return QueueItem{}, err
		} else if n == 1 {
			return s.GetQueueItem(ctx, id)
		}
	}
	return QueueItem{}, ErrNotFound
}

// Defer moves a running job back to queued with not_before set to notBefore
// without consuming a retry attempt (used for budget exhaustion and graceful
// shutdown).
func (s *Store) Defer(ctx context.Context, id int64, cause string, notBefore int64) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE validation_queue
SET state=?, last_error=?, not_before=?, attempts=CASE WHEN attempts>0 THEN attempts-1 ELSE 0 END, updated_at=?
WHERE id=? AND state=?`,
		QueueQueued, cause, notBefore, s.unix(), id, QueueRunning)
	return affected(res, err)
}

// TryReserveBackgroundCapped atomically reserves one background API call for
// indexer today if doing so stays strictly within BOTH the background share
// (BackgroundLimit(dailyCap, interactiveReserve)) AND the total daily cap
// (background_calls + interactive_calls < dailyCap). This ensures background
// work never consumes the interactive reserve and never pushes total usage
// past dailyCap after interactive searches. A non-positive dailyCap means the
// owner removed the limit: usage is recorded but never refused.
func (s *Store) TryReserveBackgroundCapped(ctx context.Context, indexer string, dailyCap int, interactiveReserve float64) (bool, error) {
	if indexer == "" {
		return false, errors.New("aiolib: indexer required")
	}
	if dailyCap <= 0 {
		// Unlimited: record usage without refusing.
		_, err := s.db.ExecContext(ctx, `INSERT INTO indexer_budget_usage(indexer,day_utc,background_calls,interactive_calls) VALUES(?,?,1,0)
ON CONFLICT(indexer,day_utc) DO UPDATE SET background_calls=indexer_budget_usage.background_calls+1`,
			indexer, DayUTC(s.now()))
		return err == nil, err
	}
	bgLimit := BackgroundLimit(dailyCap, interactiveReserve)
	if bgLimit <= 0 {
		return false, nil
	}
	var n int
	err := s.db.QueryRowContext(ctx, `INSERT INTO indexer_budget_usage(indexer,day_utc,background_calls,interactive_calls) VALUES(?,?,1,0)
ON CONFLICT(indexer,day_utc) DO UPDATE SET background_calls=indexer_budget_usage.background_calls+1
WHERE indexer_budget_usage.background_calls<? AND (indexer_budget_usage.background_calls+indexer_budget_usage.interactive_calls)<? RETURNING background_calls`,
		indexer, DayUTC(s.now()), bgLimit, dailyCap).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// SearchTarget holds the indexer search request and target quality profile for
// a validation_queue job.
type SearchTarget struct {
	Request        core.SearchRequest
	QualityProfile string
}

// TargetResolver maps a queue job (and its Monitor row when present) to a
// SearchTarget.
type TargetResolver interface {
	ResolveTarget(ctx context.Context, job QueueItem, mon *Monitor) (SearchTarget, error)
}

// TargetResolverFunc adapts a function to TargetResolver.
type TargetResolverFunc func(ctx context.Context, job QueueItem, mon *Monitor) (SearchTarget, error)

func (f TargetResolverFunc) ResolveTarget(ctx context.Context, job QueueItem, mon *Monitor) (SearchTarget, error) {
	return f(ctx, job, mon)
}

// BudgetedIndexer is one searchable Usenet indexer with a daily API call cap.
type BudgetedIndexer interface {
	Name() string
	DailyCap() int
	Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error)
	FetchNZB(ctx context.Context, rel core.Release) ([]byte, error)
}

// OptionalIndexer is implemented by indexers the owner marked optional:
// library indexing can finish without them when they are over budget or rate
// limited. An indexer that does not implement it is mandatory.
type OptionalIndexer interface {
	Optional() bool
}

// callChargedIndexer is implemented by indexers that report each real
// (uncached) network call through core.WithCallCharge. The queue charges the
// indexer's background budget from that callback, so cache hits and local
// pauses spend nothing. Other indexers are charged before each call.
type callChargedIndexer interface {
	ChargesOnAdmission() bool
}

// unlimitedIndexer is implemented by indexers whose owner turned off the
// local daily limit: the aiolib daily cap does not apply to them.
type unlimitedIndexer interface {
	UnlimitedDaily() bool
}

func indexerOptional(idx BudgetedIndexer) bool {
	o, ok := idx.(OptionalIndexer)
	return ok && o.Optional()
}

func indexerChargesOnAdmission(idx BudgetedIndexer) bool {
	c, ok := idx.(callChargedIndexer)
	return ok && c.ChargesOnAdmission()
}

// IndexerProvider returns the currently enabled Usenet indexers in priority
// order.
type IndexerProvider interface {
	Indexers() []BudgetedIndexer
}

type staticIndexers []BudgetedIndexer

func (s staticIndexers) Indexers() []BudgetedIndexer {
	return append([]BudgetedIndexer(nil), s...)
}

// StaticIndexers returns an IndexerProvider serving a fixed slice of indexers.
func StaticIndexers(indexers ...BudgetedIndexer) IndexerProvider {
	return staticIndexers(append([]BudgetedIndexer(nil), indexers...))
}

type newznabIndexer struct {
	client *newznab.Client
}

func (n newznabIndexer) Name() string  { return n.client.Name() }
func (n newznabIndexer) DailyCap() int { return n.client.DailyAPILimit() }

// Optional reports the owner's optional flag for the indexer.
func (n newznabIndexer) Optional() bool { return n.client.Config().Optional }

// ChargesOnAdmission marks newznab calls as charged only when the client
// admits an uncached network request.
func (n newznabIndexer) ChargesOnAdmission() bool { return true }

// UnlimitedDaily reports that the owner removed the local daily limit.
func (n newznabIndexer) UnlimitedDaily() bool { return n.client.Config().UnlimitedDailyLimit }

func (n newznabIndexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	return n.client.Search(ctx, req)
}

func (n newznabIndexer) FetchNZB(ctx context.Context, rel core.Release) ([]byte, error) {
	return n.client.FetchNZB(ctx, rel)
}

type newznabProvider struct {
	mgr *newznab.Manager
}

// NewznabIndexerProvider wraps Ether's *newznab.Manager as an IndexerProvider,
// exposing all enabled Usenet (non-torrent) indexers in priority order.
func NewznabIndexerProvider(mgr *newznab.Manager) IndexerProvider {
	return newznabProvider{mgr: mgr}
}

func (p newznabProvider) Indexers() []BudgetedIndexer {
	if p.mgr == nil {
		return nil
	}
	clients := p.mgr.Clients()
	out := make([]BudgetedIndexer, 0, len(clients))
	for _, cl := range clients {
		cfg := cl.Config()
		if !cfg.Enabled || cfg.IsTorrent() {
			continue
		}
		out = append(out, newznabIndexer{client: cl})
	}
	return out
}

// CandidateRanker filters and ranks raw indexer search results best-first.
// In production this is wired to Ether's resolver ranking/scoring logic.
type CandidateRanker interface {
	Rank(ctx context.Context, target SearchTarget, releases []core.Release) ([]core.Release, error)
}

// CandidateRankerFunc adapts a function to CandidateRanker.
type CandidateRankerFunc func(ctx context.Context, target SearchTarget, releases []core.Release) ([]core.Release, error)

func (f CandidateRankerFunc) Rank(ctx context.Context, target SearchTarget, releases []core.Release) ([]core.Release, error) {
	return f(ctx, target, releases)
}

// DefaultRankCandidates filters out non-Usenet and password-flagged releases
// and sorts candidates stably by Score descending, Grabs descending, PubDate
// descending, then Size descending.
func DefaultRankCandidates(_ context.Context, _ SearchTarget, releases []core.Release) ([]core.Release, error) {
	out := make([]core.Release, 0, len(releases))
	for _, r := range releases {
		if r.Protocol != "" && r.Protocol != core.ProtocolUsenet {
			continue
		}
		if r.Password {
			continue
		}
		out = append(out, r)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		if a.Grabs != b.Grabs {
			return a.Grabs > b.Grabs
		}
		if !a.PubDate.Equal(b.PubDate) {
			return a.PubDate.After(b.PubDate)
		}
		return a.Size > b.Size
	})
	return out, nil
}

// ReleaseBlocklist checks and records bad releases (backed by resolver_bad).
// *resolver.Service satisfies ReleaseBlocklist (and core.ReleaseBatchBlockChecker)
// directly.
type ReleaseBlocklist interface {
	ReleaseBlocked(ctx context.Context, releaseID string) (bool, error)
	MarkBad(ctx context.Context, releaseID string, reason string) error
}

// ReleaseValidator validates a raw .nzb document. *Validator satisfies this
// interface directly.
type ReleaseValidator interface {
	Validate(ctx context.Context, nzbData []byte) (Verdict, error)
}

// NZBStore persists validated .nzb payloads and returns the blob key stored in
// validated_releases.nzb_blob_key.
type NZBStore interface {
	PutNZB(ctx context.Context, releaseID string, nzbData []byte) (string, error)
}

// BlobCacheNZBStore stores validated .nzb files in a *blobcache.Namespace.
type BlobCacheNZBStore struct {
	ns *blobcache.Namespace
}

// NewBlobCacheNZBStore wraps a blobcache namespace as an NZBStore.
func NewBlobCacheNZBStore(ns *blobcache.Namespace) (*BlobCacheNZBStore, error) {
	if ns == nil {
		return nil, errors.New("aiolib: blobcache namespace required")
	}
	return &BlobCacheNZBStore{ns: ns}, nil
}

// PutNZB writes nzbData into the namespace and returns its content-addressed
// blob reference ("blob:<sha256>").
func (s *BlobCacheNZBStore) PutNZB(ctx context.Context, releaseID string, nzbData []byte) (string, error) {
	if len(nzbData) == 0 {
		return "", errors.New("aiolib: empty nzb payload")
	}
	key := ""
	if releaseID != "" {
		key = "nzb/" + releaseID
	}
	ref, err := s.ns.Put(ctx, key, bytes.NewReader(nzbData), int64(len(nzbData)))
	if err != nil {
		return "", err
	}
	return ref.String(), nil
}

// DurableNZBStore stores validated .nzb files in a *blobcache.DurableStore
// outside the LRU eviction cache.
type DurableNZBStore struct {
	store     *blobcache.DurableStore
	namespace string
}

// NewDurableNZBStore wraps a blobcache DurableStore as an NZBStore.
// namespace defaults to "aio_library" when empty.
func NewDurableNZBStore(store *blobcache.DurableStore, namespace string) (*DurableNZBStore, error) {
	if store == nil {
		return nil, errors.New("aiolib: durable blob store required")
	}
	if strings.TrimSpace(namespace) == "" {
		namespace = "aio_library"
	}
	return &DurableNZBStore{store: store, namespace: namespace}, nil
}

// PutNZB stages and promotes nzbData to durable storage and returns its
// "durable:<sha256>" reference.
func (s *DurableNZBStore) PutNZB(ctx context.Context, releaseID string, nzbData []byte) (string, error) {
	if len(nzbData) == 0 {
		return "", errors.New("aiolib: empty nzb payload")
	}
	up, err := s.store.BeginUpload(s.namespace, int64(len(nzbData)))
	if err != nil {
		return "", err
	}
	defer up.Close()
	name := "release.nzb"
	if releaseID != "" {
		name = releaseID + ".nzb"
	}
	staged, _, err := up.Stage(ctx, name, "application/x-nzb", bytes.NewReader(nzbData))
	if err != nil {
		return "", err
	}
	ref, err := s.store.Promote(s.namespace, staged)
	if err != nil {
		return "", err
	}
	return ref.String(), nil
}

// JobOutcome classifies the result of one QueueWorker job execution.
type JobOutcome string

const (
	OutcomeValidated JobOutcome = "validated"
	OutcomeDeferred  JobOutcome = "deferred"
	OutcomeRetried   JobOutcome = "retried"
	OutcomeFailed    JobOutcome = "failed"
)

// JobResult describes the outcome of processing one validation_queue job.
type JobResult struct {
	Job                      QueueItem
	Outcome                  JobOutcome
	Release                  *ValidatedRelease
	Verdict                  *Verdict
	CandidatesTried          int
	CandidatesSkippedBlocked int
	NotBefore                int64
	Reason                   string
}

// IndexerBudgetStatus summarizes today's API budget usage for one indexer.
type IndexerBudgetStatus struct {
	Indexer             string
	DayUTC              string
	DailyCap            int
	BackgroundLimit     int
	BackgroundCalls     int
	InteractiveCalls    int
	BackgroundRemaining int
	InteractiveReserve  float64
}

// QueueWorkerDeps groups the dependencies of QueueWorker.
type QueueWorkerDeps struct {
	Store     *Store
	Indexers  IndexerProvider
	Validator ReleaseValidator
	NZBStore  NZBStore
	Prober    ReleaseProber    // optional; fetches head/tail & container probe before marking ready
	Blocklist ReleaseBlocklist // optional; recommended in production (*resolver.Service)
	Ranker      CandidateRanker  // optional; defaults to DefaultRankCandidates
	Targets     TargetResolver   // optional; defaults to Monitor-based target resolution
	OnValidated func(ctx context.Context, rel ValidatedRelease)
}

// QueueWorkerOptions configures QueueWorker. Zero values take sensible defaults.
type QueueWorkerOptions struct {
	// InteractiveReserve is the fraction (0, 1] of each indexer's daily API
	// limit reserved strictly for interactive / play-time searches.
	// Defaults to DefaultInteractiveReserve (0.20).
	InteractiveReserve float64
	// DefaultDailyCap is used when an indexer reports DailyCap() <= 0.
	// Defaults to DefaultIndexerDailyCap (100).
	DefaultDailyCap int
	// MaxCandidates caps how many ranked candidates are fetched and validated
	// per job. Defaults to DefaultMaxCandidates (5).
	MaxCandidates int
	// MaxAttempts caps transient error retries before a job becomes failed.
	// Defaults to DefaultMaxAttempts (3).
	MaxAttempts int
	// PollInterval is how often Run polls for queued jobs when idle.
	// Defaults to DefaultPollInterval (5s).
	PollInterval time.Duration
	// RetryDelay is the backoff applied on transient job errors.
	// Defaults to DefaultRetryDelay (5m).
	RetryDelay time.Duration
	// BudgetDeferDelay overrides how long a job is deferred when indexer
	// background budgets are exhausted. Zero defers until next UTC midnight.
	BudgetDeferDelay time.Duration
	// StaleTimeout controls startup recovery of stale running jobs. Zero uses
	// DefaultStaleTimeout (15m); negative disables startup recovery.
	StaleTimeout time.Duration
	// InitialRecheckInterval sets next_check_at for newly validated releases.
	// Defaults to DefaultInitialRecheckInterval (24h).
	InitialRecheckInterval time.Duration
	// CandidateTimeout bounds one candidate's Usenet stage (Validate plus
	// Probe) so a stalled connection cannot hold the worker forever.
	// Defaults to DefaultCandidateTimeout (5m).
	CandidateTimeout time.Duration
	// HostBusyDeferDelay is how long a job is deferred, without consuming an
	// attempt, when an indexer host limiter is busy. Defaults to
	// DefaultHostBusyDeferDelay (15s).
	HostBusyDeferDelay time.Duration
	// CandidateHistoryTTL is how long the ranked candidates of an indexer
	// search stay usable for retries and replacements of the same slot.
	// Defaults to DefaultCandidateHistoryTTL (14 days).
	CandidateHistoryTTL time.Duration
	// Now overrides the clock. Nil inherits deps.Store's clock (or time.Now).
	Now func() time.Time
	// Logger overrides the logger. Nil uses slog.Default().
	Logger *slog.Logger
}

// QueueWorker processes validation_queue jobs in priority order while
// enforcing per-indexer daily API budgets and interactive quota reservation.
type QueueWorker struct {
	store     *Store
	indexers  IndexerProvider
	validator ReleaseValidator
	nzbStore  NZBStore
	prober    ReleaseProber
	blocklist ReleaseBlocklist
	ranker      CandidateRanker
	targets     TargetResolver
	onValidated func(ctx context.Context, rel ValidatedRelease)
	opts        QueueWorkerOptions
	log       *slog.Logger
	wakeCh    chan struct{}
}

// NewQueueWorker validates dependencies and constructs a QueueWorker.
func NewQueueWorker(deps QueueWorkerDeps, opts QueueWorkerOptions) (*QueueWorker, error) {
	if deps.Store == nil {
		return nil, errors.New("aiolib: store required")
	}
	if deps.Indexers == nil {
		return nil, errors.New("aiolib: indexer provider required")
	}
	if deps.Validator == nil {
		return nil, errors.New("aiolib: release validator required")
	}
	if deps.NZBStore == nil {
		return nil, errors.New("aiolib: nzb store required")
	}
	if opts.InteractiveReserve <= 0 {
		opts.InteractiveReserve = DefaultInteractiveReserve
	}
	if opts.InteractiveReserve > 1 {
		opts.InteractiveReserve = 1
	}
	if opts.DefaultDailyCap <= 0 {
		opts.DefaultDailyCap = DefaultIndexerDailyCap
	}
	if opts.MaxCandidates <= 0 {
		opts.MaxCandidates = DefaultMaxCandidates
	}
	if opts.MaxAttempts <= 0 {
		opts.MaxAttempts = DefaultMaxAttempts
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = DefaultPollInterval
	}
	if opts.RetryDelay <= 0 {
		opts.RetryDelay = DefaultRetryDelay
	}
	if opts.StaleTimeout == 0 {
		opts.StaleTimeout = DefaultStaleTimeout
	}
	if opts.InitialRecheckInterval <= 0 {
		opts.InitialRecheckInterval = DefaultInitialRecheckInterval
	}
	if opts.CandidateTimeout <= 0 {
		opts.CandidateTimeout = DefaultCandidateTimeout
	}
	if opts.HostBusyDeferDelay <= 0 {
		opts.HostBusyDeferDelay = DefaultHostBusyDeferDelay
	}
	if opts.CandidateHistoryTTL <= 0 {
		opts.CandidateHistoryTTL = DefaultCandidateHistoryTTL
	}
	if opts.Now == nil {
		if deps.Store.now != nil {
			opts.Now = deps.Store.now
		} else {
			opts.Now = time.Now
		}
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	ranker := deps.Ranker
	if ranker == nil {
		ranker = CandidateRankerFunc(DefaultRankCandidates)
	}
	return &QueueWorker{
		store:     deps.Store,
		indexers:  deps.Indexers,
		validator: deps.Validator,
		nzbStore:  deps.NZBStore,
		prober:    deps.Prober,
		blocklist: deps.Blocklist,
		ranker:      ranker,
		targets:     deps.Targets,
		onValidated: deps.OnValidated,
		opts:        opts,
		log:       log,
		wakeCh:    make(chan struct{}, 1),
	}, nil
}

// Wake nudges a running QueueWorker loop to check for queued jobs immediately.
func (w *QueueWorker) Wake() {
	select {
	case w.wakeCh <- struct{}{}:
	default:
	}
}

// ReleaseBudgetDeferred clears not_before and last_error on queued jobs
// previously deferred due to indexer background budget exhaustion and wakes the
// worker if any jobs were released.
func (w *QueueWorker) ReleaseBudgetDeferred(ctx context.Context) (int64, error) {
	n, err := w.store.ReleaseBudgetDeferred(ctx)
	if err == nil && n > 0 {
		w.Wake()
	}
	return n, err
}

// BackgroundLimitFor returns the background daily call allowance for an
// indexer with dailyCap under this worker's InteractiveReserve.
func (w *QueueWorker) BackgroundLimitFor(dailyCap int) int {
	return BackgroundLimit(w.effectiveCap(dailyCap), w.opts.InteractiveReserve)
}

func (w *QueueWorker) effectiveCap(dailyCap int) int {
	if dailyCap > 0 {
		return dailyCap
	}
	return w.opts.DefaultDailyCap
}

// BudgetStatus reports today's budget usage and remaining background allowance
// for every currently enabled indexer.
func (w *QueueWorker) BudgetStatus(ctx context.Context) ([]IndexerBudgetStatus, error) {
	indexers := w.indexers.Indexers()
	out := make([]IndexerBudgetStatus, 0, len(indexers))
	for _, idx := range indexers {
		name := idx.Name()
		u, err := w.store.BudgetFor(ctx, name)
		if err != nil {
			return nil, err
		}
		capVal := w.effectiveCap(idx.DailyCap())
		bgLimit := BackgroundLimit(capVal, w.opts.InteractiveReserve)
		remByShare := max(0, bgLimit-u.BackgroundCalls)
		remByTotal := max(0, capVal-u.BackgroundCalls-u.InteractiveCalls)
		out = append(out, IndexerBudgetStatus{
			Indexer:             name,
			DayUTC:              u.DayUTC,
			DailyCap:            capVal,
			BackgroundLimit:     bgLimit,
			BackgroundCalls:     u.BackgroundCalls,
			InteractiveCalls:    u.InteractiveCalls,
			BackgroundRemaining: min(remByShare, remByTotal),
			InteractiveReserve:  w.opts.InteractiveReserve,
		})
	}
	return out, nil
}

// recoverBacklogOnStartup self-heals jobs stranded by earlier releases: it
// requeues jobs that failed with core.ErrForegroundOnly, and releases
// budget-deferred jobs when an enabled indexer can take them now.
func (w *QueueWorker) recoverBacklogOnStartup(ctx context.Context) {
	// History older than the TTL is never read again.
	if _, err := w.store.PruneCandidateHistory(ctx, w.opts.Now().Add(-w.opts.CandidateHistoryTTL).Unix()); err != nil {
		w.log.Warn("aiolib: prune candidate history failed", "err", err)
	}
	if n, err := w.store.RequeueForegroundOnlyFailed(ctx); err != nil {
		w.log.Warn("aiolib: requeue foreground-only failures failed", "err", err)
	} else if n > 0 {
		w.log.Info("aiolib: requeued validation jobs failed by foreground-only refusal", "count", n)
	}
	if n, err := w.store.RequeueHostBusyFailed(ctx); err != nil {
		w.log.Warn("aiolib: requeue host-busy and timeout failures failed", "err", err)
	} else if n > 0 {
		w.log.Info("aiolib: requeued validation jobs failed by indexer host busy or candidate timeout", "count", n)
	}
	if !w.anyIndexerHasBackgroundBudget(ctx) {
		return
	}
	if n, err := w.store.ReleaseBudgetDeferred(ctx); err != nil {
		w.log.Warn("aiolib: release budget-deferred jobs failed", "err", err)
	} else if n > 0 {
		w.log.Info("aiolib: released budget-deferred validation jobs", "count", n)
	}
}

// anyIndexerHasBackgroundBudget reports whether an enabled indexer is
// unlimited, optional, or has background allowance left today.
func (w *QueueWorker) anyIndexerHasBackgroundBudget(ctx context.Context) bool {
	for _, idx := range w.indexers.Indexers() {
		if indexerOptional(idx) {
			return true
		}
		if u, ok := idx.(unlimitedIndexer); ok && u.UnlimitedDaily() {
			return true
		}
		capVal := w.effectiveCap(idx.DailyCap())
		if capVal <= 0 {
			return true
		}
		u, err := w.store.BudgetFor(ctx, idx.Name())
		if err != nil {
			continue
		}
		remByShare := BackgroundLimit(capVal, w.opts.InteractiveReserve) - u.BackgroundCalls
		remByTotal := capVal - u.BackgroundCalls - u.InteractiveCalls
		if remByShare > 0 && remByTotal > 0 {
			return true
		}
	}
	return false
}

// Run loops claiming and executing queued validation jobs until ctx is
// cancelled. On startup, if StaleTimeout > 0, it returns stale running jobs
// back to queued.
func (w *QueueWorker) Run(ctx context.Context) error {
	if w.opts.StaleTimeout > 0 {
		cutoff := w.opts.Now().Add(-w.opts.StaleTimeout).Unix()
		if n, err := w.store.RequeueStale(ctx, cutoff); err != nil {
			w.log.Warn("aiolib: requeue stale jobs failed", "err", err)
		} else if n > 0 {
			w.log.Info("aiolib: requeued stale validation jobs", "count", n)
		}
	}
	w.recoverBacklogOnStartup(ctx)

	timer := time.NewTimer(w.opts.PollInterval)
	defer timer.Stop()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, worked, err := w.RunOnce(ctx)
		if err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			w.log.Warn("aiolib: queue job execution error", "err", err)
		}
		if worked {
			continue
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(w.opts.PollInterval)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-w.wakeCh:
		case <-timer.C:
		}
	}
}

// RunOnce claims at most one highest-priority runnable job and executes it.
// worked is false when no runnable job is queued.
func (w *QueueWorker) RunOnce(ctx context.Context) (res JobResult, worked bool, err error) {
	if err := ctx.Err(); err != nil {
		return JobResult{}, false, err
	}
	job, err := w.store.ClaimNextPrioritized(ctx)
	if errors.Is(err, ErrNotFound) {
		return JobResult{}, false, nil
	}
	if err != nil {
		return JobResult{}, false, err
	}
	res, err = w.processJob(ctx, job)
	return res, true, err
}

func (w *QueueWorker) processJob(ctx context.Context, job QueueItem) (JobResult, error) {
	res := JobResult{Job: job}

	target, terminalErr, err := w.resolveTarget(ctx, job)
	if err != nil {
		if ctx.Err() != nil {
			w.deferShutdown(job.ID)
			return res, ctx.Err()
		}
		if terminalErr {
			return w.failPermanent(ctx, res, err.Error())
		}
		return w.failTransient(ctx, res, err.Error())
	}

	indexers := w.indexers.Indexers()
	if len(indexers) == 0 {
		return w.failPermanent(ctx, res, "no indexers configured")
	}

	// Search each enabled indexer whose background daily budget allows a call.
	idxByName := make(map[string]BudgetedIndexer, len(indexers))
	var (
		rawReleases   []core.Release
		budget        budgetTally
		lastSearchErr error
		hostBusy      bool // an indexer search was refused by its host limiter
	)
	for _, idx := range indexers {
		idxByName[idx.Name()] = idx
	}

	// Runner-ups from the last search come first: a retry or a decay
	// replacement often needs only the next candidate, not another search.
	// Manual jobs always search fresh.
	if job.Reason != ReasonManual {
		hres, handled, herr := w.tryCandidateHistory(ctx, job, target, idxByName, res)
		if handled {
			return hres, herr
		}
	}
	// Search every indexer concurrently. Results land in per-indexer slots
	// and merge in configured indexer order, so ranking stays deterministic.
	searchCtx := queueIndexerContext(ctx)
	outcomes := make([]indexerSearchOutcome, len(indexers))
	var swg sync.WaitGroup
	for i, idx := range indexers {
		swg.Add(1)
		go func(i int, idx BudgetedIndexer) {
			defer swg.Done()
			outcomes[i] = w.searchIndexer(searchCtx, idx, target.Request)
		}(i, idx)
	}
	swg.Wait()
	if err := ctx.Err(); err != nil {
		w.deferShutdown(job.ID)
		return res, err
	}
	for _, o := range outcomes {
		if o.reserveErr != nil {
			return w.failTransient(ctx, res, fmt.Sprintf("budget reserve %s: %v", o.name, o.reserveErr))
		}
	}
	for _, o := range outcomes {
		switch {
		case o.budgetExhausted:
			budget.exhausted(o.optional)
		case o.err != nil:
			budget.searched++
			lastSearchErr = o.err
			if errors.Is(o.err, core.ErrIndexerHostBusy) {
				hostBusy = true
			}
		default:
			budget.searched++
			rawReleases = append(rawReleases, o.releases...)
		}
	}

	if len(rawReleases) == 0 {
		if budget.shouldDefer() {
			return w.deferBudgetExhausted(ctx, res, "indexer background budget exhausted")
		}
		if hostBusy {
			return w.deferHostBusy(ctx, res, lastSearchErr)
		}
		if lastSearchErr != nil {
			return w.failTransient(ctx, res, fmt.Sprintf("indexer search failed: %v", lastSearchErr))
		}
		return w.failPermanent(ctx, res, "no releases found")
	}

	merged := dedupeReleases(rawReleases)
	ranked, err := w.ranker.Rank(ctx, target, merged)
	if err != nil {
		if ctx.Err() != nil {
			w.deferShutdown(job.ID)
			return res, ctx.Err()
		}
		return w.failTransient(ctx, res, fmt.Sprintf("rank candidates: %v", err))
	}
	if len(ranked) == 0 {
		if budget.shouldDefer() {
			return w.deferBudgetExhausted(ctx, res, "no ranked candidates from budgeted indexers")
		}
		return w.failPermanent(ctx, res, "no eligible candidates after ranking")
	}

	// Filter out releases already present in resolver_bad.
	candidates, skippedBlocked, err := w.filterBlocked(ctx, ranked)
	if err != nil {
		if ctx.Err() != nil {
			w.deferShutdown(job.ID)
			return res, ctx.Err()
		}
		return w.failTransient(ctx, res, fmt.Sprintf("blocklist lookup: %v", err))
	}
	res.CandidatesSkippedBlocked = skippedBlocked
	w.rememberCandidates(ctx, job, target, candidates)
	if len(candidates) == 0 {
		if budget.shouldDefer() {
			return w.deferBudgetExhausted(ctx, res, "all searchable candidates blocklisted; remaining indexers over budget")
		}
		return w.failPermanent(ctx, res, "all ranked candidates are blocklisted")
	}

	// Try ranked candidates in order up to MaxCandidates.
	st := candidateRun{budget: budget}
	res, err = w.tryCandidates(ctx, job, target, candidates, idxByName, res, &st)
	if err != nil || !st.ranOut {
		return res, err
	}
	return w.finishCandidates(ctx, res, st)
}

// candidateRun carries what tryCandidates learned when no candidate passed.
type candidateRun struct {
	// ranOut is set when every candidate was tried or skipped without a pass;
	// otherwise tryCandidates returned a final result.
	ranOut           bool
	tried            int
	budgetDeferred   bool
	optionalSkipped  bool // a candidate's only copies sit on over-budget optional indexers
	lastBadReason    string
	lastTransientErr error
	budget           budgetTally
}

// retryable reports whether the run stopped for a reason a fresh indexer
// search cannot fix: a transient error or an exhausted budget.
func (st candidateRun) retryable() bool {
	return st.budgetDeferred || st.optionalSkipped || st.lastTransientErr != nil || st.budget.mandatory > 0
}

// tryCandidates fetches and validates candidates in rank order, up to
// MaxCandidates. It returns a final result when a candidate passes or the job
// must stop; otherwise it sets st.ranOut and the caller decides what is next.
func (w *QueueWorker) tryCandidates(ctx context.Context, job QueueItem, target SearchTarget, candidates []core.Release, idxByName map[string]BudgetedIndexer, res JobResult, st *candidateRun) (JobResult, error) {
	var (
		tried            int
		budgetDeferred   bool
		optionalSkipped  bool // a candidate's only copies sit on over-budget optional indexers
		lastBadReason    string
		lastTransientErr error
	)
	for _, cand := range candidates {
		if tried >= w.opts.MaxCandidates {
			break
		}
		if err := ctx.Err(); err != nil {
			w.deferShutdown(job.ID)
			return res, err
		}

		cand.ID = releaseIDFor(cand)
		nzbData, fetchedCopy, fetchState, ferr := w.fetchCandidateNZB(ctx, cand, idxByName)
		switch fetchState {
		case fetchBudgetExhausted:
			budgetDeferred = true
			continue
		case fetchOptionalBudgetExhausted:
			optionalSkipped = true
			continue
		case fetchCanceled:
			w.deferShutdown(job.ID)
			return res, ctx.Err()
		case fetchNotFound:
			tried++
			reason := fmt.Sprintf("nzb unavailable: %v", ferr)
			lastBadReason = reason
			w.markBad(ctx, cand.ID, reason)
			continue
		case fetchTransientError:
			tried++
			lastTransientErr = ferr
			continue
		}

		tried++
		candCtx, cancelCand := context.WithTimeout(ctx, w.opts.CandidateTimeout)
		verdict, verr := w.validator.Validate(candCtx, nzbData)
		if ctx.Err() != nil {
			cancelCand()
			w.deferShutdown(job.ID)
			return res, ctx.Err()
		}
		if candCtx.Err() != nil {
			cancelCand()
			lastTransientErr = candidateTimeoutErr(w.opts.CandidateTimeout, verr)
			continue
		}
		if verr != nil {
			cancelCand()
			if errors.Is(verr, nzb.ErrInvalid) {
				reason := fmt.Sprintf("invalid nzb: %v", verr)
				lastBadReason = reason
				w.markBad(ctx, cand.ID, reason)
				continue
			}
			lastTransientErr = verr
			continue
		}
		if !verdict.Playable() {
			cancelCand()
			reason := strings.TrimSpace(verdict.Reason)
			if reason == "" {
				reason = string(verdict.Status)
			}
			lastBadReason = reason
			w.markBad(ctx, cand.ID, reason)
			continue
		}

		// Optional head/tail container probe before persisting ready row.
		var probeRes ProbeResult
		if w.prober != nil {
			pr, perr := w.prober.Probe(candCtx, fetchedCopy, nzbData, verdict)
			if ctx.Err() != nil {
				cancelCand()
				w.deferShutdown(job.ID)
				return res, ctx.Err()
			}
			if candCtx.Err() != nil {
				cancelCand()
				lastTransientErr = candidateTimeoutErr(w.opts.CandidateTimeout, perr)
				continue
			}
			if perr != nil {
				cancelCand()
				if errors.Is(perr, ErrProbeRejected) || IsProbeRejection(perr) {
					reason := perr.Error()
					lastBadReason = reason
					w.markBad(ctx, cand.ID, reason)
					continue
				}
				lastTransientErr = perr
				continue
			}
			probeRes = pr
		}
		cancelCand()

		// Passed validation: persist .nzb and upsert ready row in validated_releases.
		storedID := releaseIDFor(fetchedCopy)
		blobKey, perr := w.nzbStore.PutNZB(ctx, storedID, nzbData)
		if perr != nil {
			if ctx.Err() != nil {
				w.deferShutdown(job.ID)
				return res, ctx.Err()
			}
			res.CandidatesTried = tried
			return w.failTransient(ctx, res, fmt.Sprintf("store nzb blob: %v", perr))
		}
		now := w.opts.Now()
		vrel := ValidatedRelease{
			CatalogKey:     job.CatalogKey,
			Season:         job.Season,
			Episode:        job.Episode,
			ReleaseID:      storedID,
			ReleaseTitle:   fetchedCopy.Name,
			Indexer:        fetchedCopy.Indexer,
			QualityProfile: target.QualityProfile,
			SizeBytes:      fetchedCopy.Size,
			NZBBlobKey:     blobKey,
			Status:         ReleaseReady,
			PAR2Repairable: verdict.Status == StatusRepairable,
			CheckedAt:      now.Unix(),
			NextCheckAt:    now.Add(w.opts.InitialRecheckInterval).Unix(),
			CheckStage:     0,
		}
		probeRes.ApplyTo(&vrel)
		stored, uerr := w.store.UpsertValidatedRelease(ctx, vrel)
		if uerr != nil {
			res.CandidatesTried = tried
			return w.failTransient(ctx, res, fmt.Sprintf("upsert validated release: %v", uerr))
		}
		if aerr := w.store.Ack(ctx, job.ID); aerr != nil {
			return res, aerr
		}
		if w.onValidated != nil {
			w.onValidated(ctx, stored)
		}
		res.Outcome = OutcomeValidated
		res.Release = &stored
		res.Verdict = &verdict
		res.CandidatesTried = tried
		return res, nil
	}

	st.ranOut = true
	st.tried = tried
	st.budgetDeferred = budgetDeferred
	st.optionalSkipped = optionalSkipped
	st.lastBadReason = lastBadReason
	st.lastTransientErr = lastTransientErr
	res.CandidatesTried = tried
	return res, nil
}

// rememberCandidates stores the ranked, unblocked candidates of a fresh search
// so later attempts for the slot can reuse the runner-ups. A write failure only
// costs a future search, so it is logged and otherwise ignored.
func (w *QueueWorker) rememberCandidates(ctx context.Context, job QueueItem, target SearchTarget, candidates []core.Release) {
	if len(candidates) > MaxStoredCandidates {
		candidates = candidates[:MaxStoredCandidates]
	}
	stored := make([]core.Release, len(candidates))
	for i, c := range candidates {
		c.ID = releaseIDFor(c)
		stored[i] = c
	}
	if err := w.store.PutCandidateHistory(ctx, job.CatalogKey, job.Season, job.Episode, target.QualityProfile, stored); err != nil && ctx.Err() == nil {
		w.log.Warn("aiolib: failed to store candidate history", "job_id", job.ID, "err", err)
	}
}

// tryCandidateHistory tries the stored runner-ups for the job's slot without
// searching any indexer. It reports handled when the job reached a final
// result: a candidate passed, or a transient error or budget limit means a
// search would not help. When the history is absent, expired, blocklisted or
// exhausted it reports not handled and the caller searches the indexers.
func (w *QueueWorker) tryCandidateHistory(ctx context.Context, job QueueItem, target SearchTarget, idxByName map[string]BudgetedIndexer, res JobResult) (JobResult, bool, error) {
	stored, searchedAt, err := w.store.GetCandidateHistory(ctx, job.CatalogKey, job.Season, job.Episode, target.QualityProfile)
	if err != nil {
		if !errors.Is(err, ErrNotFound) && ctx.Err() == nil {
			w.log.Warn("aiolib: candidate history lookup failed", "job_id", job.ID, "err", err)
		}
		return res, false, nil
	}
	if age := w.opts.Now().Sub(time.Unix(searchedAt, 0)); age > w.opts.CandidateHistoryTTL {
		return res, false, nil
	}
	candidates, skipped, err := w.filterBlocked(ctx, stored)
	if err != nil {
		// The live path reports blocklist failures; don't fail the job here.
		return res, false, nil
	}
	if len(candidates) == 0 {
		return res, false, nil
	}
	res.CandidatesSkippedBlocked = skipped
	w.log.Debug("aiolib: trying stored candidates before searching",
		"job_id", job.ID,
		"stored", len(stored),
		"eligible", len(candidates),
	)
	st := candidateRun{}
	out, err := w.tryCandidates(ctx, job, target, candidates, idxByName, res, &st)
	if err != nil || !st.ranOut {
		return out, true, err
	}
	if st.retryable() {
		out, err = w.finishCandidates(ctx, out, st)
		return out, true, err
	}
	return res, false, nil
}

// finishCandidates turns a candidate run that found nothing into the job's
// final deferral or failure.
func (w *QueueWorker) finishCandidates(ctx context.Context, res JobResult, st candidateRun) (JobResult, error) {
	tried, budgetDeferred, optionalSkipped := st.tried, st.budgetDeferred, st.optionalSkipped
	lastBadReason, lastTransientErr, budget := st.lastBadReason, st.lastTransientErr, st.budget
	res.CandidatesTried = tried
	if budgetDeferred || (budget.mandatory > 0 && tried == 0) {
		return w.deferBudgetExhausted(ctx, res, "indexer background budget exhausted")
	}
	if lastTransientErr != nil {
		if errors.Is(lastTransientErr, core.ErrIndexerHostBusy) {
			return w.deferHostBusy(ctx, res, lastTransientErr)
		}
		return w.failTransient(ctx, res, lastTransientErr.Error())
	}
	if budget.mandatory > 0 {
		return w.deferBudgetExhausted(ctx, res, "candidates from available indexers failed; remaining indexers over budget")
	}
	if optionalSkipped && lastBadReason == "" {
		// Only optional indexers could have served the NZB: retry on the
		// normal schedule rather than waiting for the next UTC day.
		return w.failTransient(ctx, res, "optional indexer budget exhausted")
	}
	reason := "candidates exhausted"
	if lastBadReason != "" {
		reason = fmt.Sprintf("candidates exhausted (last: %s)", lastBadReason)
	}
	return w.failPermanent(ctx, res, reason)
}

type fetchOutcome int

const (
	fetchOK fetchOutcome = iota
	fetchBudgetExhausted
	fetchOptionalBudgetExhausted // only optional indexers were over budget
	fetchNotFound
	fetchTransientError
	fetchCanceled
)

// fetchCandidateNZB tries to reserve background budget and download the .nzb
// for cand, falling back to any alternate indexer copies merged in
// cand.Fallbacks if the primary indexer has exhausted its budget or is absent.
func (w *QueueWorker) fetchCandidateNZB(ctx context.Context, cand core.Release, idxByName map[string]BudgetedIndexer) ([]byte, core.Release, fetchOutcome, error) {
	copies := make([]core.Release, 0, 1+len(cand.Fallbacks))
	copies = append(copies, cand)
	copies = append(copies, cand.Fallbacks...)

	var (
		mandatoryExhausted bool
		optionalExhausted  bool
		anyNotFound        bool
		lastErr            error
	)
	for _, rel := range copies {
		idx, ok := idxByName[rel.Indexer]
		if !ok {
			continue
		}
		optional := indexerOptional(idx)
		exhausted := func() {
			if optional {
				optionalExhausted = true
			} else {
				mandatoryExhausted = true
			}
		}
		// The owner enabled this queue, so its NZB downloads are not
		// speculative grabs that a background context must refuse.
		fctx := core.WithSpeculativeGrabs(queueIndexerContext(ctx))
		var charge *callCharger
		if indexerChargesOnAdmission(idx) {
			charge = w.newCallCharger(idx)
			fctx = core.WithCallCharge(fctx, charge.charge)
		} else {
			allowed, berr := w.reserveBackground(ctx, idx)
			if berr != nil {
				lastErr = berr
				continue
			}
			if !allowed {
				exhausted()
				continue
			}
		}
		data, err := idx.FetchNZB(fctx, rel)
		if berr := charge.storeErr(); berr != nil {
			lastErr = berr
			continue
		}
		if err == nil {
			return data, rel, fetchOK, nil
		}
		if ctx.Err() != nil {
			return nil, rel, fetchCanceled, ctx.Err()
		}
		if errors.Is(err, core.ErrBudgetExhausted) {
			exhausted()
			continue
		}
		if errors.Is(err, core.ErrNotFound) {
			anyNotFound = true
			lastErr = err
			continue
		}
		lastErr = err
	}
	if mandatoryExhausted {
		return nil, cand, fetchBudgetExhausted, core.ErrBudgetExhausted
	}
	if optionalExhausted {
		return nil, cand, fetchOptionalBudgetExhausted, core.ErrBudgetExhausted
	}
	if anyNotFound {
		return nil, cand, fetchNotFound, lastErr
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("aiolib: indexer %q not available", cand.Indexer)
	}
	return nil, cand, fetchTransientError, lastErr
}

func (w *QueueWorker) resolveTarget(ctx context.Context, job QueueItem) (target SearchTarget, terminal bool, err error) {
	var monPtr *Monitor
	mon, merr := w.store.GetMonitor(ctx, job.CatalogKey)
	switch {
	case merr == nil:
		monPtr = &mon
	case errors.Is(merr, ErrNotFound):
	default:
		return SearchTarget{}, false, merr
	}

	if w.targets != nil {
		t, err := w.targets.ResolveTarget(ctx, job, monPtr)
		if err != nil {
			return SearchTarget{}, errors.Is(err, ErrNotFound) || errors.Is(err, core.ErrNotFound), err
		}
		if t.QualityProfile == "" && monPtr != nil {
			t.QualityProfile = monPtr.QualityProfile
		}
		return t, false, nil
	}
	if monPtr == nil {
		return SearchTarget{}, true, fmt.Errorf("monitor %d: %w", job.CatalogKey, ErrNotFound)
	}
	req := core.SearchRequest{
		Type:    core.TypeMovie,
		IDs:     core.IDs{TMDB: monPtr.TMDBID, TVDB: monPtr.TVDBID},
		Season:  job.Season,
		Episode: job.Episode,
	}
	if monPtr.MediaType == MediaShow || job.Season > 0 || job.Episode > 0 {
		req.Type = core.TypeEpisode
	}
	return SearchTarget{
		Request:        req,
		QualityProfile: monPtr.QualityProfile,
	}, false, nil
}

func (w *QueueWorker) filterBlocked(ctx context.Context, ranked []core.Release) ([]core.Release, int, error) {
	if w.blocklist == nil {
		return ranked, 0, nil
	}
	ids := make([]string, 0, len(ranked))
	for _, r := range ranked {
		if id := releaseIDFor(r); id != "" {
			ids = append(ids, id)
		}
	}
	var blocked map[string]bool
	if batch, ok := w.blocklist.(core.ReleaseBatchBlockChecker); ok {
		var err error
		blocked, err = batch.ReleasesBlocked(ctx, ids)
		if err != nil {
			return nil, 0, err
		}
	} else {
		blocked = make(map[string]bool, len(ids))
		for _, id := range ids {
			if _, seen := blocked[id]; seen {
				continue
			}
			isBad, err := w.blocklist.ReleaseBlocked(ctx, id)
			if err != nil {
				return nil, 0, err
			}
			blocked[id] = isBad
		}
	}
	out := make([]core.Release, 0, len(ranked))
	skipped := 0
	for _, r := range ranked {
		if blocked[releaseIDFor(r)] {
			skipped++
			continue
		}
		out = append(out, r)
	}
	return out, skipped, nil
}

func (w *QueueWorker) markBad(ctx context.Context, releaseID, reason string) {
	if w.blocklist == nil || releaseID == "" {
		return
	}
	if err := w.blocklist.MarkBad(ctx, releaseID, reason); err != nil {
		w.log.Warn("aiolib: failed to mark bad release", "release_id", releaseID, "reason", reason, "err", err)
	}
}

func (w *QueueWorker) deferBudgetExhausted(ctx context.Context, res JobResult, reason string) (JobResult, error) {
	notBefore := w.budgetDeferUntil().Unix()
	if err := w.store.Defer(ctx, res.Job.ID, reason, notBefore); err != nil {
		return res, err
	}
	res.Outcome = OutcomeDeferred
	res.NotBefore = notBefore
	res.Reason = reason
	return res, nil
}

func (w *QueueWorker) deferShutdown(jobID int64) {
	// Best-effort return to queue on context cancellation.
	dctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = w.store.Defer(dctx, jobID, "", 0)
}

func (w *QueueWorker) failPermanent(ctx context.Context, res JobResult, reason string) (JobResult, error) {
	// job.Attempts is at least 1 after ClaimNextPrioritized, so maxAttempts=1
	// transitions running -> failed immediately.
	if err := w.store.Fail(ctx, res.Job.ID, humanizeQueueError(reason), 0, 1); err != nil {
		return res, err
	}
	res.Outcome = OutcomeFailed
	res.Reason = reason
	return res, nil
}

func (w *QueueWorker) failTransient(ctx context.Context, res JobResult, reason string) (JobResult, error) {
	retryAt := w.opts.Now().Add(w.opts.RetryDelay).Unix()
	if err := w.store.Fail(ctx, res.Job.ID, humanizeQueueError(reason), retryAt, w.opts.MaxAttempts); err != nil {
		return res, err
	}
	if res.Job.Attempts >= w.opts.MaxAttempts {
		res.Outcome = OutcomeFailed
	} else {
		res.Outcome = OutcomeRetried
		res.NotBefore = retryAt
	}
	res.Reason = reason
	return res, nil
}

// deferHostBusy returns a job to the queue shortly, without consuming an
// attempt, because an indexer's host limiter refused the call.
func (w *QueueWorker) deferHostBusy(ctx context.Context, res JobResult, cause error) (JobResult, error) {
	notBefore := w.opts.Now().Add(w.opts.HostBusyDeferDelay).Unix()
	reason := humanizeQueueError(cause.Error())
	if err := w.store.Defer(ctx, res.Job.ID, reason, notBefore); err != nil {
		return res, err
	}
	res.Outcome = OutcomeDeferred
	res.NotBefore = notBefore
	res.Reason = reason
	w.log.Debug("aiolib: indexer host busy; deferring validation job",
		"job_id", res.Job.ID,
		"catalog_key", res.Job.CatalogKey,
		"not_before", notBefore,
		"err", cause,
	)
	return res, nil
}

// humanizeQueueError turns a technical job failure into the short English
// message stored in validation_queue.last_error. The full error stays in the
// logs. Budget deferral reasons pass through unchanged so
// Store.ReleaseBudgetDeferred still matches them.
func humanizeQueueError(raw string) string {
	l := strings.ToLower(raw)
	has := func(subs ...string) bool {
		for _, sub := range subs {
			if strings.Contains(l, sub) {
				return true
			}
		}
		return false
	}
	switch {
	case has("budget exhausted", "budgeted indexers", "over budget"):
		return raw
	case has("indexer host busy"):
		return "Waiting for indexer (host busy)"
	case has("candidate validation timed out"):
		const marker = "timed out after "
		if i := strings.Index(l, marker); i >= 0 {
			rest := raw[i+len(marker):]
			if j := strings.IndexAny(rest, ":, "); j >= 0 {
				rest = rest[:j]
			}
			if d, err := time.ParseDuration(rest); err == nil {
				return "Usenet check timed out after " + formatShortDuration(d) + " (provider slow or busy)"
			}
		}
		return "Usenet check timed out (provider slow or busy)"
	case has("430 no such article", "article missing", "missing articles"):
		return "Release incomplete on Usenet (missing articles)"
	case has("native container probe failed", "probe failed", "invalid nzb"):
		return "Release failed media check (corrupt or unsupported)"
	case has("no releases found"):
		return "No releases found on indexers"
	case has("no eligible candidates after ranking"):
		return "No releases matched quality profile"
	case has("all ranked candidates are blocklisted"):
		return "All matching releases are blocklisted"
	}
	return raw
}

// formatShortDuration renders d without zero tails: 5m0s becomes 5m.
func formatShortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

func (w *QueueWorker) budgetDeferUntil() time.Time {
	now := w.opts.Now()
	if w.opts.BudgetDeferDelay > 0 {
		return now.Add(w.opts.BudgetDeferDelay)
	}
	return nextUTCMidnight(now)
}

func nextUTCMidnight(now time.Time) time.Time {
	u := now.UTC()
	return time.Date(u.Year(), u.Month(), u.Day()+1, 0, 0, 0, 0, time.UTC)
}

func releaseIDFor(r core.Release) string {
	if r.ID != "" {
		return r.ID
	}
	sum := sha256.Sum256([]byte(r.Indexer + "\x00" + r.GUID + "\x00" + r.Name))
	return hex.EncodeToString(sum[:16])
}

func dedupeReleases(releases []core.Release) []core.Release {
	seen := make(map[string]int, len(releases))
	out := make([]core.Release, 0, len(releases))
	for _, r := range releases {
		key := releaseDedupeKey(r)
		if idx, ok := seen[key]; ok {
			dup := r
			dup.Fallbacks = nil
			out[idx].Fallbacks = append(out[idx].Fallbacks, dup)
			continue
		}
		seen[key] = len(out)
		r.Fallbacks = append([]core.Release(nil), r.Fallbacks...)
		out = append(out, r)
	}
	return out
}

func releaseDedupeKey(r core.Release) string {
	name := strings.ToLower(strings.TrimSpace(r.Name))
	if name == "" {
		return "id|" + releaseIDFor(r)
	}
	if r.Size > 0 {
		return fmt.Sprintf("%s|%d", name, r.Size)
	}
	return name
}

// queueIndexerContext tags the validation queue's indexer searches and NZB
// downloads as background analysis work, so newznab counts them as
// background: they take background host slots, leaving the last per-host
// slot to interactive and playback searches, and respect the 80% background /
// 20% playback reserve without being capped by newznab's 10% warmupShare
// discovery ceiling.
func queueIndexerContext(ctx context.Context) context.Context {
	return core.WithBackgroundAnalysis(ctx)
}

// indexerSearchOutcome is one indexer's share of a job's candidate search.
type indexerSearchOutcome struct {
	name            string
	optional        bool
	releases        []core.Release
	budgetExhausted bool  // the indexer's background budget is spent
	reserveErr      error // budget store failure; fails the job transiently
	err             error // search failure
}

// searchIndexer reserves one background call on idx and runs the search.
func (w *QueueWorker) searchIndexer(ctx context.Context, idx BudgetedIndexer, req core.SearchRequest) indexerSearchOutcome {
	name := idx.Name()
	out := indexerSearchOutcome{name: name, optional: indexerOptional(idx)}
	if err := ctx.Err(); err != nil {
		out.err = err
		return out
	}
	var charge *callCharger
	if indexerChargesOnAdmission(idx) {
		// Charged when the client admits an uncached call, not here.
		charge = w.newCallCharger(idx)
		ctx = core.WithCallCharge(ctx, charge.charge)
	} else {
		ok, berr := w.reserveBackground(ctx, idx)
		if berr != nil {
			if ctx.Err() != nil {
				out.err = ctx.Err()
				return out
			}
			out.reserveErr = berr
			return out
		}
		if !ok {
			out.budgetExhausted = true
			return out
		}
	}
	rels, serr := idx.Search(ctx, req)
	if berr := charge.storeErr(); berr != nil {
		if ctx.Err() != nil {
			out.err = ctx.Err()
			return out
		}
		out.reserveErr = berr
		return out
	}
	if serr != nil {
		if errors.Is(serr, core.ErrBudgetExhausted) && ctx.Err() == nil {
			out.budgetExhausted = true
			return out
		}
		out.err = serr
		return out
	}
	out.releases = make([]core.Release, 0, len(rels))
	for _, r := range rels {
		if r.Indexer == "" {
			r.Indexer = name
		}
		r.ID = releaseIDFor(r)
		out.releases = append(out.releases, r)
	}
	return out
}

// budgetTally counts how a job's indexers fared against their budgets.
type budgetTally struct {
	mandatory int // mandatory indexers over budget
	optional  int // optional indexers over budget
	searched  int // indexers searched without hitting their budget
}

func (b *budgetTally) exhausted(optional bool) {
	if optional {
		b.optional++
	} else {
		b.mandatory++
	}
}

// shouldDefer decides whether a job with no usable release waits for budget:
// when a mandatory indexer was over budget, or when nothing could be searched
// at all and an optional indexer was over budget.
func (b budgetTally) shouldDefer() bool {
	return b.mandatory > 0 || (b.searched == 0 && b.optional > 0)
}

// errAIOLibCap reports that the aiolib daily cap for an indexer is spent.
var errAIOLibCap = fmt.Errorf("aiolib daily cap: %w", core.ErrBudgetExhausted)

// reserveBackground reserves one background call for idx under the aiolib
// daily cap. An indexer whose owner removed the local daily limit records
// usage but is never refused.
func (w *QueueWorker) reserveBackground(ctx context.Context, idx BudgetedIndexer) (bool, error) {
	capVal := w.effectiveCap(idx.DailyCap())
	if u, ok := idx.(unlimitedIndexer); ok && u.UnlimitedDaily() {
		capVal = 0
	}
	return w.store.TryReserveBackgroundCapped(ctx, idx.Name(), capVal, w.opts.InteractiveReserve)
}

// callCharger charges one indexer's background budget for each uncached call
// its client admits. A refusal surfaces as core.ErrBudgetExhausted from the
// call; a store failure is kept for the caller to fail the job.
type callCharger struct {
	w   *QueueWorker
	idx BudgetedIndexer
	mu  sync.Mutex
	err error
}

func (w *QueueWorker) newCallCharger(idx BudgetedIndexer) *callCharger {
	return &callCharger{w: w, idx: idx}
}

func (c *callCharger) charge(ctx context.Context, _, _ string) error {
	ok, err := c.w.reserveBackground(ctx, c.idx)
	if err != nil {
		c.mu.Lock()
		c.err = err
		c.mu.Unlock()
		return err
	}
	if !ok {
		return errAIOLibCap
	}
	return nil
}

// storeErr returns the budget store failure seen by charge, if any. A nil
// receiver (an indexer charged before the call) has none.
func (c *callCharger) storeErr() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// candidateTimeoutErr describes a candidate whose Usenet stage hit its
// per-candidate deadline; cause is whatever the stalled call returned.
func candidateTimeoutErr(d time.Duration, cause error) error {
	if cause == nil || errors.Is(cause, context.DeadlineExceeded) {
		return fmt.Errorf("candidate validation timed out after %s: %w", d, context.DeadlineExceeded)
	}
	return fmt.Errorf("candidate validation timed out after %s: %w", d, cause)
}
