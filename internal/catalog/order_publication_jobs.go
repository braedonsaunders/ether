package catalog

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

func init() {
	store.Register("catalog", 114, `
CREATE TABLE catalog_order_publication_jobs (
 show_key BIGINT PRIMARY KEY,
 generation BIGINT NOT NULL DEFAULT 1,
 position BIGINT NOT NULL DEFAULT 0,
 phase INTEGER NOT NULL DEFAULT 0,
 before_season INTEGER NOT NULL DEFAULT 2147483647,
 failures INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX catalog_order_publication_ready ON catalog_order_publication_jobs(position,show_key) WHERE failures<3 AND phase>=0;
CREATE TABLE catalog_order_policy_upgrade (pending INTEGER PRIMARY KEY);
INSERT INTO catalog_order_policy_upgrade(pending) VALUES(1);
INSERT INTO catalog_order_publication_jobs(show_key)
 SELECT show_key FROM catalog_episode_order
 UNION SELECT show_key FROM catalog_order_manifest WHERE provider<>'tmdb' OR order_kind<>'aired'
 UNION SELECT show_key FROM catalog_release_crosswalk;
`)
	store.Register("catalog", 115, `ALTER TABLE catalog_order_publication_jobs ADD COLUMN priority_season INTEGER NOT NULL DEFAULT -1;`)
	store.Register("catalog", 116, `
ALTER TABLE catalog_order_publication_jobs ADD COLUMN eligible_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE catalog_order_publication_jobs ADD COLUMN leased_until BIGINT NOT NULL DEFAULT 0;
DROP INDEX catalog_order_publication_ready;
CREATE INDEX catalog_order_publication_ready ON catalog_order_publication_jobs(eligible_at,position,show_key) WHERE failures<3 AND phase>=0;
CREATE TABLE catalog_order_policy_version (id INTEGER PRIMARY KEY, version BIGINT NOT NULL);
INSERT INTO catalog_order_policy_version VALUES(1,0);
`)
	// A job is never terminal: the ready index no longer hides failed rows.
	// refresh=0 marks a job queued by a policy or membership write, which
	// re-reads a provider only when the show's selection has to change.
	// plex_identity=1 asks for Plex's own layout as well (phases 6 and 7).
	store.Register("catalog", 118, `
ALTER TABLE catalog_order_publication_jobs ADD COLUMN refresh INTEGER NOT NULL DEFAULT 1;
ALTER TABLE catalog_order_publication_jobs ADD COLUMN plex_identity INTEGER NOT NULL DEFAULT 0;
DROP INDEX catalog_order_publication_ready;
CREATE INDEX catalog_order_publication_ready ON catalog_order_publication_jobs(eligible_at,position,show_key) WHERE phase>=0;
CREATE INDEX catalog_order_publication_leased ON catalog_order_publication_jobs(leased_until) WHERE leased_until>0;
CREATE TABLE catalog_order_provider_state (id INTEGER PRIMARY KEY, signature TEXT NOT NULL);
`)
	// Another node's enqueue wakes this node's consumer. Claims, retries and
	// cursor advances never touch generation, so they publish nothing.
	store.Register("catalog", 119, "")
	store.RegisterDialect("catalog", 119, store.Postgres,
		store.PostgresCacheInvalidationSQL("catalog_order_publication_jobs", orderJobsTopic, "generation"))
}

const orderJobsTopic = "invalidate:catalog-order-jobs"

type orderJob struct {
	show          core.RatingKey
	generation    int64
	phase         int
	before        int
	priority      int
	nextPriority  int
	nextPhase     int
	nextBefore    int
	lease         int64
	failures      int
	refresh       bool
	plexIdentity  bool
	policyVersion int64
	policy        EffectiveEpisodeOrder
	candidates    []core.EpisodeOrder
	plexScope     string
}

// Phases of one show's publication. A finished job keeps its row at -1.
// Phases up to orderPhaseGroups read what a provider refresh owes; the SQL
// in orderJobRestartSQL names that bound.
const (
	orderPhaseSelect       = 0 // choose the order and publish its season headers
	orderPhaseSeasons      = 1 // its seasons, one per step
	orderPhaseNamed        = 2 // TVDB's own layout, for release translation
	orderPhaseNamedSeasons = 3
	orderPhaseCrosswalk    = 4
	orderPhaseGroups       = 5 // the episode groups viewers saved for the show
	orderPhasePlex         = 6 // Plex's own layout, for episode GUIDs
	orderPhasePlexSeasons  = 7
	orderPhaseDone         = -1
)

type orderJobKey struct{}

var errOrderPolicyChanged = errors.New("episode order policy changed")

// StartOrderPublication runs one consumer of the durable write-side queue.
// Restart drains already recorded jobs; it does not walk the catalogue.
func (c *Catalog) StartOrderPublication(ctx context.Context, acquire func(context.Context) (func(), error), fence func(context.Context, *sql.Tx) error) <-chan struct{} {
	c.orderPublicationLease = acquire
	c.orderPublicationFence = fence
	wake := make(chan struct{}, 1)
	c.orderPublicationWake.Store(&wake)
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.runOrderPublication(ctx, wake)
	}()
	return done
}

func (c *Catalog) WakeOrderPublication() {
	if wake := c.orderPublicationWake.Load(); wake != nil {
		select {
		case *wake <- struct{}{}:
		default:
		}
	}
}

// QueueOrderPublication asks for the listed shows to be read from their
// providers again, once per batch. Use the original write transaction when
// admission and publication must be crash-atomic, then signal the worker
// after that transaction commits.
func (c *Catalog) QueueOrderPublication(ctx context.Context, keys ...core.RatingKey) error {
	if err := c.recordOrderPublication(ctx, c.db, keys, true); err != nil {
		return err
	}
	c.WakeOrderPublication()
	return nil
}

// RecordOrderPublication commits a provider refresh alongside the write that
// changed the show's own metadata. WakeOrderPublication is called only after
// that transaction commits.
func (c *Catalog) RecordOrderPublication(ctx context.Context, tx *sql.Tx, keys ...core.RatingKey) error {
	if c == nil {
		return nil
	}
	return c.recordOrderPublication(ctx, tx, keys, true)
}

// RecordOrderMembership commits a re-evaluation alongside a write that
// changed which libraries hold the listed shows. The provider's data did not
// change, so the job fetches only when the show's selection has to.
func (c *Catalog) RecordOrderMembership(ctx context.Context, tx *sql.Tx, keys ...core.RatingKey) error {
	if c == nil {
		return nil
	}
	return c.recordOrderPublication(ctx, tx, keys, false)
}

// SetLibrariesChooseOrder installs the test of whether any library selects
// an episode order of its own. It runs inside the write that asks.
func (c *Catalog) SetLibrariesChooseOrder(choose func(context.Context, *sql.Tx) (bool, error)) {
	if choose == nil {
		c.librariesChooseOrder.Store(nil)
		return
	}
	c.librariesChooseOrder.Store(&choose)
}

// summaryMovesOrder reports whether a change to a TMDB show's summary can
// change the order its policy asks for. A summary can only move the show
// between libraries. While no library selects an order and TMDB's own is the
// server's first choice, that chooses nothing, and a show new to the
// catalogue is already read in the order it would be given: there is no job
// to record.
func (c *Catalog) summaryMovesOrder(ctx context.Context, tx *sql.Tx) (bool, error) {
	choose := c.librariesChooseOrder.Load()
	if choose == nil {
		return true, nil
	}
	if first := c.orderCandidates(core.EpisodeOrder{}, core.EpisodeOrder{}); len(first) == 0 || first[0] != tmdbAired {
		return true, nil
	}
	return (*choose)(ctx, tx)
}

type orderJobWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// A new write restarts the show's job. A provider refresh it still owes
// stays owed, whatever queued the restart.
const orderJobRestartSQL = ` ON CONFLICT(show_key) DO UPDATE SET generation=catalog_order_publication_jobs.generation+1,
 position=excluded.position,phase=0,before_season=2147483647,priority_season=-1,failures=0,eligible_at=0,
 refresh=CASE WHEN catalog_order_publication_jobs.refresh=1 AND catalog_order_publication_jobs.phase BETWEEN 0 AND 5
 THEN 1 ELSE excluded.refresh END`

func (c *Catalog) recordOrderPublication(ctx context.Context, db orderJobWriter, keys []core.RatingKey, refresh bool) error {
	seen := map[core.RatingKey]bool{}
	args := make([]any, 0, 600)
	flush := func() error {
		if len(args) == 0 {
			return nil
		}
		values := strings.Repeat("(?,?,?),", len(args)/3)
		_, err := db.ExecContext(ctx, `INSERT INTO catalog_order_publication_jobs(show_key,position,refresh) VALUES `+
			strings.TrimSuffix(values, ",")+orderJobRestartSQL, args...)
		args = args[:0]
		return err
	}
	now := c.now().UnixNano()
	owed := 0
	if refresh {
		owed = 1
	}
	keys = slices.Clone(keys)
	slices.Sort(keys)
	for _, key := range keys {
		if key.Kind() != core.KindShow || seen[key] {
			continue
		}
		seen[key] = true
		args = append(args, key, now, owed)
		if len(args) == cap(args) {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}

const (
	orderJobLease   = 3 * time.Minute
	orderJobAttempt = 2 * time.Minute
	// A failing job keeps its place and is tried again for as long as it
	// stays queued: 1, 2, 4 … minutes, then every orderJobRetryCap.
	orderJobRetryCap = 256 * time.Minute
	// Only a failed queue statement or a lost claim is followed by a timed
	// re-read; neither happens on an idle queue.
	orderQueueErrorWait = 5 * time.Second
	orderClaimLostWait  = time.Second
)

func orderJobRetryDelay(failures int) time.Duration {
	return min(time.Minute<<min(max(failures, 0), 8), orderJobRetryCap)
}

var errOrderStepIncomplete = errors.New("episode order step did not publish")

// nextOrderJobDue is the idle consumer's only statement: one read of when
// the next job can be claimed (-1 when the queue is empty). A row is due once
// both its retry time and any other consumer's lease have passed.
func (c *Catalog) nextOrderJobDue(ctx context.Context, now time.Time) (int64, error) {
	var ready, leased int64
	err := c.db.QueryRowContext(ctx, `SELECT
 COALESCE((SELECT eligible_at FROM catalog_order_publication_jobs
 WHERE phase>=0 AND leased_until<=? ORDER BY eligible_at,position,show_key LIMIT 1),-1),
 COALESCE((SELECT MIN(CASE WHEN eligible_at>leased_until THEN eligible_at ELSE leased_until END)
 FROM catalog_order_publication_jobs WHERE phase>=0 AND leased_until>0 AND leased_until>?),-1)`,
		now.UnixNano(), now.UnixNano()).Scan(&ready, &leased)
	if err != nil {
		return -1, err
	}
	if ready < 0 || leased >= 0 && leased < ready {
		return leased, nil
	}
	return ready, nil
}

func (c *Catalog) claimOrderJob(ctx context.Context, now time.Time) (orderJob, error) {
	job := orderJob{lease: now.Add(orderJobLease).UnixNano()}
	// On PostgreSQL a consumer that loses the race takes the next row
	// instead of waiting for the winner's row lock.
	skip := ""
	if store.DialectOf(c.db) == store.Postgres {
		skip = " FOR UPDATE SKIP LOCKED"
	}
	var refresh, plexIdentity int
	err := c.db.QueryRowContext(ctx, `UPDATE catalog_order_publication_jobs SET leased_until=?
 WHERE show_key=(SELECT show_key FROM catalog_order_publication_jobs
 WHERE phase>=0 AND eligible_at<=? AND leased_until<=? ORDER BY eligible_at,position,show_key LIMIT 1`+skip+`)
 AND phase>=0 AND eligible_at<=? AND leased_until<=?
 RETURNING show_key,generation,phase,before_season,priority_season,failures,refresh,plex_identity`,
		job.lease, now.UnixNano(), now.UnixNano(), now.UnixNano(), now.UnixNano()).
		Scan(&job.show, &job.generation, &job.phase, &job.before, &job.priority, &job.failures, &refresh, &plexIdentity)
	job.refresh, job.plexIdentity = refresh != 0, plexIdentity != 0
	return job, err
}

// runOrderPublication sleeps until the next durable due time or a wake. It
// writes only to claim a row that the read showed to be due, so a consumer
// with nothing to do issues no statement at all.
func (c *Catalog) runOrderPublication(ctx context.Context, wake <-chan struct{}) {
	for ctx.Err() == nil {
		now := time.Now()
		due, err := c.nextOrderJobDue(ctx, now)
		wait := time.Duration(-1) // until woken
		switch {
		case err != nil:
			wait = orderQueueErrorWait
		case due < 0:
		case due > now.UnixNano():
			wait = time.Until(time.Unix(0, due))
		default:
			var job orderJob
			if job, err = c.claimOrderJob(ctx, now); err == nil {
				err = c.runOrderJob(ctx, job)
			}
			if err == nil {
				continue
			}
			wait = orderQueueErrorWait
			if errors.Is(err, sql.ErrNoRows) {
				// Another consumer holds every due row at this instant.
				err, wait = nil, orderClaimLostWait
			}
		}
		if err != nil && ctx.Err() == nil {
			c.log.Warn("catalog: episode order queue", "err", err)
		}
		var elapsed <-chan time.Time
		var timer *time.Timer
		if wait >= 0 {
			timer = time.NewTimer(wait)
			elapsed = timer.C
		}
		select {
		case <-ctx.Done():
		case <-wake:
		case <-elapsed:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

func (c *Catalog) runOrderJob(ctx context.Context, job orderJob) error {
	job.nextPriority = job.priority
	attempt, cancel := context.WithTimeout(ctx, orderJobAttempt)
	err := c.publishOrderJobStep(attempt, &job)
	cancel()
	if err == nil && ctx.Err() == nil {
		// A step succeeds only by committing its cursor, which also returns
		// the lease. One that still holds it published nothing; that
		// includes a step a newer write overtook, whose lease is returned
		// below without counting a failure.
		var held int
		switch readErr := c.db.QueryRowContext(ctx, `SELECT 1 FROM catalog_order_publication_jobs
 WHERE show_key=? AND leased_until=?`, job.show, job.lease).Scan(&held); {
		case errors.Is(readErr, sql.ErrNoRows):
			return nil
		case readErr != nil:
			return readErr
		}
		err = errOrderStepIncomplete
	}
	if err != nil && ctx.Err() == nil {
		c.log.Debug("catalog: episode order still pending", "show", job.show, "phase", job.phase, "err", err)
		delay := orderJobRetryDelay(job.failures)
		increment := 1
		if errors.Is(err, errOrderPolicyChanged) {
			increment, delay = 0, time.Second
		}
		if _, retryErr := c.db.ExecContext(ctx, `UPDATE catalog_order_publication_jobs
 SET failures=failures+?,eligible_at=?,leased_until=0
 WHERE show_key=? AND generation=? AND leased_until=?`, increment, time.Now().Add(delay).UnixNano(), job.show, job.generation, job.lease); retryErr != nil {
			return retryErr
		}
		// If a write superseded this generation it retained our lease until
		// the provider call returned. Release it without changing its retry state.
		_, err = c.db.ExecContext(ctx, `UPDATE catalog_order_publication_jobs SET leased_until=0 WHERE show_key=? AND leased_until=?`, job.show, job.lease)
	}
	return err
}

const firstOrderJobSeason = 2147483647

func (job *orderJob) advance(phase, before int) {
	job.nextPhase, job.nextBefore = phase, before
	if phase != job.phase {
		job.nextPriority = -1
	}
}

// follow moves to the first step of a later phase, or finishes the job.
func (job *orderJob) follow(phase int) {
	if phase == orderPhaseDone {
		job.advance(orderPhaseDone, 0)
		return
	}
	job.advance(phase, firstOrderJobSeason)
}

func (c *Catalog) publishOrderJobStep(ctx context.Context, job *orderJob) error {
	show, err := c.storedTitle(ctx, job.show)
	if errors.Is(err, core.ErrNotFound) || err == nil && (show.Type != core.TypeShow || show.ManualType == "show") {
		_, err := c.db.ExecContext(ctx, `UPDATE catalog_order_publication_jobs SET phase=-1,leased_until=0
 WHERE show_key=? AND generation=? AND leased_until=?`, job.show, job.generation, job.lease)
		if err == nil {
			_, err = c.db.ExecContext(ctx, `UPDATE catalog_order_publication_jobs SET leased_until=0 WHERE show_key=? AND leased_until=?`, job.show, job.lease)
		}
		return err
	}
	if err != nil {
		return err
	}
	if err := c.db.QueryRowContext(ctx, `SELECT version FROM catalog_order_policy_version WHERE id=1`).Scan(&job.policyVersion); err != nil {
		return err
	}
	job.policy, err = c.episodeOrderPolicy(ctx, show)
	if err != nil {
		return err
	}
	job.candidates = c.orderCandidates(job.policy.Override, job.policy.LibraryDefault)
	job.plexScope = metadataScope(c.metadataSources.Get(core.MetadataPlex))
	ctx = context.WithValue(core.WithMetadataRefresh(ctx), orderJobKey{}, job)
	switch job.phase {
	case orderPhaseSelect:
		if len(job.candidates) == 0 {
			job.follow(orderPhaseDone)
			return c.withdrawOrderJob(ctx, show)
		}
		if !job.refresh && job.policy.Order == job.candidates[0] {
			// A policy or membership write queued this job, and the published
			// selection is already the one that policy asks for. Nothing the
			// provider holds has changed, so nothing is read from it.
			return c.keepOrderSelection(ctx, show, job)
		}
		if job.policy.Order == tmdbAired && job.candidates[0] == tmdbAired && !show.Key.Allocated() {
			// TMDB's own order is the show's mirror, which is read when the
			// show is first opened. One nobody has opened has no mirror to
			// bring up to date, and reading it here would copy every season
			// of every show a sync or a library refresh names.
			var detail int
			err := c.db.QueryRowContext(ctx, `SELECT detail FROM catalog_titles WHERE key=?`, show.Key).Scan(&detail)
			if err == nil && detail == 0 {
				return c.keepOrderSelection(ctx, show, job)
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		ctx = context.WithValue(ctx, expectedOrderOverrideKey{}, job.policy.Override)
		job.follow(orderPhaseSeasons)
		return c.refreshSelectedOrder(ctx, show, job.policy.Override, job.policy.LibraryDefault, false)
	case orderPhaseSeasons:
		more, err := c.publishOrderJobSeason(ctx, show, job.policy.Order, job)
		if more || err != nil {
			return err
		}
		return c.followOrderStep(ctx, show, job, orderPhaseNamed)
	case orderPhaseNamed:
		return c.publishNamedOrderManifest(ctx, show, job, tvdbAired, orderPhaseNamedSeasons, orderPhaseCrosswalk)
	case orderPhaseNamedSeasons:
		more, err := c.publishOrderJobSeason(ctx, show, tvdbAired, job)
		if more || err != nil {
			return err
		}
		return c.followOrderStep(ctx, show, job, orderPhaseCrosswalk)
	case orderPhaseCrosswalk:
		next := c.plexOrderPhase(job)
		if job.refresh && c.savedOrderGroups.Load() != nil {
			next = orderPhaseGroups
		}
		if !crosswalkOrder(job.policy.Order) {
			return c.followOrderStep(ctx, show, job, next)
		}
		job.follow(next)
		return c.publishCommittedCrosswalk(c.bindOrderAccount(ctx, c.metadataSources.Get(job.policy.Order.Source)), show, job.policy.Order)
	case orderPhaseGroups:
		// The provider's data changed. A group a viewer saved for this show
		// is read again here, on the write side, so new episodes of an
		// airing show reach it without any reader fetching.
		if refresh := c.savedOrderGroups.Load(); refresh != nil && job.refresh {
			if err := (*refresh)(ctx, show.Key); err != nil {
				return err
			}
		}
		return c.followOrderStep(ctx, show, job, c.plexOrderPhase(job))
	case orderPhasePlex:
		if !c.wantsPlexIdentity(job) {
			return c.followOrderStep(ctx, show, job, orderPhaseDone)
		}
		return c.publishNamedOrderManifest(ctx, show, job, plexAired, orderPhasePlexSeasons, orderPhaseDone)
	default:
		if c.wantsPlexIdentity(job) {
			more, err := c.publishOrderJobSeason(ctx, show, plexAired, job)
			if more || err != nil {
				return err
			}
		}
		return c.followOrderStep(ctx, show, job, orderPhaseDone)
	}
}

// publishNamedOrderManifest publishes a provider's own layout beside the
// selected one: TVDB's for release translation, Plex's for episode GUIDs.
// A provider that has no provable record of the show ends that layout's
// phases; any other failure is retried.
func (c *Catalog) publishNamedOrderManifest(ctx context.Context, show *core.Title, job *orderJob, order core.EpisodeOrder, seasons, skip int) error {
	source := c.metadataSources.Get(order.Source)
	if source == nil || !source.Configured() || job.policy.Order == order {
		return c.followOrderStep(ctx, show, job, skip)
	}
	ctx = c.bindOrderAccount(ctx, source)
	ref, err := c.resolveProviderShow(ctx, show, source, false)
	if err == nil {
		job.follow(seasons)
		err = c.refreshOrderManifest(context.WithValue(ctx, publishedShowRefKey{}, ref), show, order, source)
	}
	if errors.Is(err, core.ErrNotFound) || errors.Is(err, core.ErrMetadataIdentity) {
		return c.followOrderStep(ctx, show, job, skip)
	}
	return err
}

// SetSavedOrderGroupRefresh installs the reader of viewers' saved episode
// groups. A job that read a show's provider calls it once, as its own step.
func (c *Catalog) SetSavedOrderGroupRefresh(refresh func(context.Context, core.RatingKey) error) {
	if refresh == nil {
		c.savedOrderGroups.Store(nil)
		return
	}
	c.savedOrderGroups.Store(&refresh)
}

// plexOrderPhase is where a job goes once the selected order is published.
func (c *Catalog) plexOrderPhase(job *orderJob) int {
	if c.wantsPlexIdentity(job) {
		return orderPhasePlex
	}
	return orderPhaseDone
}

// The Plex layout is published only for shows whose play state was sent to
// Plex, and only while it is not already the selected order.
func (c *Catalog) wantsPlexIdentity(job *orderJob) bool {
	plex := c.metadataSources.Get(core.MetadataPlex)
	return job.plexIdentity && job.plexScope != "" && plex != nil && plex.Configured() && job.policy.Order != plexAired
}

// followOrderStep commits a cursor move for a step that published nothing.
func (c *Catalog) followOrderStep(ctx context.Context, show *core.Title, job *orderJob, phase int) error {
	job.follow(phase)
	release, err := c.acquireOrderPublication(ctx, "")
	if err != nil {
		return err
	}
	defer release()
	tx, err := c.beginOrderWrite(ctx, show.Key)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return tx.Commit()
}

// keepOrderSelection finishes a job whose show already has the selection its
// policy asks for. It records the policy's first choice, which readers fall
// back to while the selected provider is switched off, and returns to the
// Plex layout only when that was requested and is not complete.
func (c *Catalog) keepOrderSelection(ctx context.Context, show *core.Title, job *orderJob) error {
	next := orderPhaseDone
	if c.wantsPlexIdentity(job) {
		plex := c.bindOrderAccount(ctx, c.metadataSources.Get(core.MetadataPlex))
		seasons, stamp, err := c.orderManifest(plex, show.Key, plexAired)
		if err != nil {
			return err
		}
		if stamp == 0 || slices.ContainsFunc(seasons, func(season orderSeason) bool { return season.fetched <= 0 }) {
			next = orderPhasePlex
		}
	}
	job.follow(next)
	release, err := c.acquireOrderPublication(ctx, "")
	if err != nil {
		return err
	}
	defer release()
	tx, err := c.beginOrderWrite(ctx, show.Key)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	primary := job.policy.LibraryDefault
	result, err := tx.ExecContext(ctx, `UPDATE catalog_resolved_order SET primary_provider=?,primary_kind=?
 WHERE show_key=? AND (primary_provider<>? OR primary_kind<>?)`, primary.Source, primary.Kind, show.Key, primary.Source, primary.Kind)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed == 0 {
		return tx.Commit()
	}
	return c.commitOrderWrite(tx)
}

func (c *Catalog) publishOrderJobSeason(ctx context.Context, show *core.Title, order core.EpisodeOrder, job *orderJob) (bool, error) {
	if order.Source == "" {
		return false, nil
	}
	first := job.before == firstOrderJobSeason && job.priority == -1
	next := func(season int) {
		if first {
			job.nextPriority = season
			job.advance(job.phase, firstOrderJobSeason)
		} else {
			job.advance(job.phase, season)
		}
	}
	if order == tmdbAired && !show.Key.Allocated() {
		var season int
		query := `SELECT t.season FROM catalog_titles t
 WHERE t.show_key=? AND t.type='season' AND t.season<? AND t.season<>? AND ` + canonicalSeason("t")
		args := []any{show.Key, job.before, job.priority}
		if first {
			query += ` ORDER BY CASE WHEN t.season>0 AND t.released_ts<=? AND (t.detail=0 OR t.detail_at=0) THEN 0
 WHEN t.season>0 AND t.released_ts<=? THEN 1 ELSE 2 END, t.season DESC LIMIT 1`
			now := c.now().Unix()
			args = append(args, now, now)
		} else {
			query += ` ORDER BY t.season DESC LIMIT 1`
		}
		err := c.db.QueryRowContext(ctx, query, args...).Scan(&season)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		client := c.tmdb()
		if client == nil || !c.TMDBConfigured() {
			return false, core.ErrNotAvailable
		}
		fetch := client.SeasonDetails
		if fresh, ok := client.(interface {
			SeasonDetailsFresh(context.Context, int64, int) (*tmdb.SeasonDetails, error)
		}); ok {
			fetch = fresh.SeasonDetailsFresh
		}
		details, err := fetch(ctx, show.IDs.TMDB, season)
		if err != nil {
			return false, err
		}
		if details == nil || details.SeasonNumber != season {
			return false, core.ErrMetadataIdentity
		}
		next(season)
		return true, c.storeSeasonDetails(ctx, show, details, false)
	}
	source := c.metadataSources.Get(order.Source)
	if source == nil || !source.Configured() {
		return false, core.ErrNotAvailable
	}
	ctx = c.bindOrderAccount(ctx, source)
	seasons, _, err := c.orderManifest(ctx, show.Key, order)
	if err != nil {
		return false, err
	}
	if season, found := nextOrderJobSeason(seasons, job, c.now(), first); found {
		ref, err := c.resolveProviderShow(ctx, show, source, false)
		if err != nil {
			return false, err
		}
		next(season.Season)
		return true, c.refreshOrderSeason(ctx, show, order, season, source, ref)
	}
	return false, nil
}

func nextOrderJobSeason(seasons []orderSeason, job *orderJob, now time.Time, first bool) (orderSeason, bool) {
	var best orderSeason
	rank := 3
	for i := len(seasons) - 1; i >= 0; i-- {
		season := seasons[i]
		if season.Season >= job.before || season.Season == job.priority {
			continue
		}
		if !first {
			return season, true
		}
		r := 2
		if season.Season > 0 && !metadataDate(season.AirDate).After(now) {
			r = 1
			if season.fetched <= orderSeasonDue {
				r = 0
			}
		}
		if r < rank {
			best, rank = season, r
		}
	}
	return best, rank < 3
}

func (c *Catalog) acquireOrderPublication(ctx context.Context, provider core.MetadataSourceID) (func(), error) {
	job, _ := ctx.Value(orderJobKey{}).(*orderJob)
	if c.orderPublicationLease == nil || (job == nil && provider != core.MetadataPlex) {
		return func() {}, nil
	}
	release, err := c.orderPublicationLease(ctx)
	if err != nil {
		return nil, err
	}
	if job != nil {
		show, err := c.storedTitle(ctx, job.show)
		if err == nil {
			var policy EffectiveEpisodeOrder
			policy, err = c.episodeOrderPolicy(ctx, show)
			// Only what selects the order is compared. A show that moves to
			// another library with the same default keeps its publication.
			if err == nil && (policy.Override != job.policy.Override || policy.LibraryDefault != job.policy.LibraryDefault ||
				metadataScope(c.metadataSources.Get(core.MetadataPlex)) != job.plexScope ||
				!slices.Equal(c.orderCandidates(policy.Override, policy.LibraryDefault), job.candidates)) {
				err = errOrderPolicyChanged
			}
		}
		if err != nil {
			release()
			return nil, err
		}
	}
	return release, nil
}

func (c *Catalog) fenceOrderJob(ctx context.Context, tx *sql.Tx) error {
	if c.orderPublicationFence != nil && (ctx.Value(orderJobKey{}) != nil || orderAccountScope(ctx) != "") {
		if err := c.orderPublicationFence(ctx, tx); err != nil {
			return err
		}
	}
	job, _ := ctx.Value(orderJobKey{}).(*orderJob)
	if job == nil {
		return nil
	}
	query := `SELECT version FROM catalog_order_policy_version WHERE id=1`
	if store.DialectOf(c.db) == store.Postgres {
		query += ` FOR SHARE`
	}
	var version int64
	if err := tx.QueryRowContext(ctx, query).Scan(&version); err != nil {
		return err
	}
	if version != job.policyVersion {
		return errOrderPolicyChanged
	}
	// Advance in the publication transaction: any failed write rolls the
	// cursor and lease back together with the metadata.
	result, err := tx.ExecContext(ctx, `UPDATE catalog_order_publication_jobs
 SET phase=?,before_season=?,priority_season=?,failures=0,eligible_at=0,leased_until=0,position=?
 WHERE show_key=? AND generation=? AND leased_until=? AND leased_until>?`,
		job.nextPhase, job.nextBefore, job.nextPriority, time.Now().UnixNano(), job.show, job.generation, job.lease, time.Now().UnixNano())
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.Join(core.ErrNotAvailable, err)
	}
	var current core.EpisodeOrder
	err = tx.QueryRowContext(ctx, `SELECT provider,order_kind FROM catalog_episode_order WHERE show_key=?`, job.show).Scan(&current.Source, &current.Kind)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if current != job.policy.Override {
		return core.ErrNotAvailable
	}
	return nil
}

func (c *Catalog) withdrawOrderJob(ctx context.Context, show *core.Title) error {
	release, err := c.acquireOrderPublication(ctx, "")
	if err != nil {
		return err
	}
	defer release()
	tx, err := c.beginOrderWrite(ctx, show.Key)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_resolved_order WHERE show_key=?`, show.Key); err != nil {
		return err
	}
	return c.commitOrderWrite(tx)
}

// RecordOrderPolicyChange re-evaluates the old and new scopes in the policy
// transaction, including jobs that have not yet published a selection. The
// version fences steps already running against the previous policy. No
// provider is read for a show whose selection the edit leaves alone.
func (c *Catalog) RecordOrderPolicyChange(ctx context.Context, tx *sql.Tx, filters ...core.Filter) error {
	var where []string
	args := []any{c.now().UnixNano()}
	for _, filter := range filters {
		filter.Type = core.TypeShow
		condition, bind, err := c.HomeMembershipWhere(filter)
		if err != nil {
			return err
		}
		where = append(where, "("+condition+")")
		args = append(args, bind...)
	}
	if len(where) == 0 {
		return nil
	}
	if err := c.RecordOrderPolicyVersion(ctx, tx); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO catalog_order_publication_jobs(show_key,position,refresh)
 SELECT t.key,?,0 FROM catalog_titles t WHERE t.type='show' AND t.manual_type<>'show' AND (`+strings.Join(where, " OR ")+`) ORDER BY t.key`+
		orderJobRestartSQL, args...)
	return err
}

// RecordOrderPolicyVersion fences running steps against a policy write that
// records its own affected shows.
func (c *Catalog) RecordOrderPolicyVersion(ctx context.Context, tx *sql.Tx) error {
	if c == nil {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE catalog_order_policy_version SET version=version+1 WHERE id=1`)
	return err
}

// OrderProviderChange describes a settings edit that can change which order
// shows select.
type OrderProviderChange struct {
	// Providers narrows the edit to shows that use or prefer them. Empty
	// covers every show with a published or pending order.
	Providers []core.MetadataSourceID
	// Refresh is set when the provider's own data or credentials changed,
	// so unchanged selections are read again too.
	Refresh bool
	// Signature names the settings this edit produced. Every node observes
	// the same edit; only the first to record its signature queues the jobs.
	Signature string
}

// QueueOrderProviderChanges re-evaluates published selections, overrides and
// pending jobs on a provider or fallback edit. A default-policy edit also
// affects pre-upgrade shows with only a manifest.
func (c *Catalog) QueueOrderProviderChanges(ctx context.Context, change OrderProviderChange) error {
	owed := 0
	if change.Refresh {
		owed = 1
	}
	resolved, overrides, args := "", "", []any{c.now().UnixNano(), owed}
	if len(change.Providers) > 0 {
		marks := strings.TrimSuffix(strings.Repeat("?,", len(change.Providers)), ",")
		overrides = " WHERE provider IN (" + marks + ")"
		resolved = overrides + " OR primary_provider IN (" + marks + ")"
		for range 3 {
			for _, p := range change.Providers {
				args = append(args, string(p))
			}
		}
	}
	// Fallback changes can affect a show whose preferred source is unchanged.
	legacy := ""
	if len(change.Providers) == 0 {
		legacy = ` UNION SELECT m.show_key FROM catalog_order_manifest m
 WHERE NOT EXISTS (SELECT 1 FROM catalog_resolved_order r WHERE r.show_key=m.show_key)`
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if change.Signature != "" {
		result, err := tx.ExecContext(ctx, `INSERT INTO catalog_order_provider_state(id,signature) VALUES(1,?)
 ON CONFLICT(id) DO UPDATE SET signature=excluded.signature WHERE catalog_order_provider_state.signature<>excluded.signature`, change.Signature)
		if err != nil {
			return err
		}
		if recorded, err := result.RowsAffected(); err != nil || recorded == 0 {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_order_publication_jobs(show_key,position,refresh)
 SELECT show_key,?,? FROM (SELECT show_key FROM catalog_resolved_order`+resolved+`
 UNION SELECT show_key FROM catalog_episode_order`+overrides+`
 UNION SELECT show_key FROM catalog_order_publication_jobs WHERE phase>=0`+legacy+`) affected WHERE 1=1`+orderJobRestartSQL, args...); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	c.WakeOrderPublication()
	return nil
}
