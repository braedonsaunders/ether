package catalog

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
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
}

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
	policyVersion int64
	policy        EffectiveEpisodeOrder
	candidates    []core.EpisodeOrder
	plexScope     string
}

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

// QueueOrderPublication records only the affected show keys, once per batch.
// Use the original write transaction when admission and publication must be
// crash-atomic, then signal the worker after that transaction commits.
func (c *Catalog) QueueOrderPublication(ctx context.Context, keys ...core.RatingKey) error {
	if err := c.recordOrderPublication(ctx, c.db, keys); err != nil {
		return err
	}
	c.WakeOrderPublication()
	return nil
}

// RecordOrderPublication commits the job alongside the originating write.
// WakeOrderPublication is called only after that transaction commits.
func (c *Catalog) RecordOrderPublication(ctx context.Context, tx *sql.Tx, keys ...core.RatingKey) error {
	if c == nil {
		return nil
	}
	return c.recordOrderPublication(ctx, tx, keys)
}

type orderJobWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (c *Catalog) recordOrderPublication(ctx context.Context, db orderJobWriter, keys []core.RatingKey) error {
	seen := map[core.RatingKey]bool{}
	args := make([]any, 0, 400)
	flush := func() error {
		if len(args) == 0 {
			return nil
		}
		values := strings.Repeat("(?,?),", len(args)/2)
		_, err := db.ExecContext(ctx, `INSERT INTO catalog_order_publication_jobs(show_key,position) VALUES `+strings.TrimSuffix(values, ",")+`
 ON CONFLICT(show_key) DO UPDATE SET generation=catalog_order_publication_jobs.generation+1,
 position=excluded.position, phase=0, before_season=2147483647, priority_season=-1, failures=0,eligible_at=0`, args...)
		args = args[:0]
		return err
	}
	now := c.now().UnixNano()
	keys = slices.Clone(keys)
	slices.Sort(keys)
	for _, key := range keys {
		if key.Kind() != core.KindShow || seen[key] {
			continue
		}
		seen[key] = true
		args = append(args, key, now)
		if len(args) == cap(args) {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}

func (c *Catalog) runOrderPublication(ctx context.Context, wake <-chan struct{}) {
	const readyWait = 5 * time.Second
	for ctx.Err() == nil {
		job := orderJob{}
		now := time.Now()
		job.lease = now.Add(3 * time.Minute).UnixNano()
		err := c.db.QueryRowContext(ctx, `UPDATE catalog_order_publication_jobs SET leased_until=?
 WHERE show_key=(SELECT show_key FROM catalog_order_publication_jobs
 WHERE failures<3 AND phase>=0 AND eligible_at<=? AND leased_until<=? ORDER BY eligible_at,position,show_key LIMIT 1)
 AND failures<3 AND phase>=0 AND eligible_at<=? AND leased_until<=?
 RETURNING show_key,generation,phase,before_season,priority_season,failures`,
			job.lease, now.UnixNano(), now.UnixNano(), now.UnixNano(), now.UnixNano()).
			Scan(&job.show, &job.generation, &job.phase, &job.before, &job.priority, &job.failures)
		if err == nil {
			err = c.runOrderJob(ctx, job)
			if err == nil {
				continue
			}
		}
		if ctx.Err() == nil && !errors.Is(err, sql.ErrNoRows) {
			c.log.Warn("catalog: episode order queue", "err", err)
		}
		timer := time.NewTimer(readyWait)
		select {
		case <-ctx.Done():
		case <-wake:
		case <-timer.C:
		}
		timer.Stop()
	}
}

func (c *Catalog) runOrderJob(ctx context.Context, job orderJob) error {
	job.nextPriority = job.priority
	attempt, cancel := context.WithTimeout(ctx, 2*time.Minute)
	err := c.publishOrderJobStep(attempt, &job)
	cancel()
	if err != nil && ctx.Err() == nil {
		c.log.Debug("catalog: episode order still pending", "show", job.show, "phase", job.phase, "err", err)
		delay := time.Minute << job.failures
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
	named := c.metadataSources.Get(core.MetadataTVDB)
	switch job.phase {
	case 0:
		if len(job.candidates) == 0 {
			job.advance(-1, 0)
			return c.withdrawOrderJob(ctx, show)
		}
		ctx = context.WithValue(ctx, expectedOrderOverrideKey{}, job.policy.Override)
		job.advance(1, firstOrderJobSeason)
		return c.refreshSelectedOrder(ctx, show, job.policy.Override, job.policy.LibraryDefault, false)
	case 1:
		more, err := c.publishOrderJobSeason(ctx, show, job.policy.Order, job)
		if more || err != nil {
			return err
		}
		return c.advanceEmptyOrderStep(ctx, show, job, 2, firstOrderJobSeason)
	case 2:
		if named == nil || !named.Configured() || job.policy.Order == tvdbAired {
			return c.advanceEmptyOrderStep(ctx, show, job, 4, 0)
		}
		ref, err := c.resolveProviderShow(ctx, show, named, false)
		if errors.Is(err, core.ErrNotFound) || errors.Is(err, core.ErrMetadataIdentity) {
			return c.advanceEmptyOrderStep(ctx, show, job, 4, 0)
		}
		if err != nil {
			return err
		}
		job.advance(3, firstOrderJobSeason)
		return c.refreshOrderManifest(context.WithValue(ctx, publishedShowRefKey{}, ref), show, tvdbAired, named)
	case 3:
		more, err := c.publishOrderJobSeason(ctx, show, tvdbAired, job)
		if more || err != nil {
			return err
		}
		return c.advanceEmptyOrderStep(ctx, show, job, 4, 0)
	default:
		if !crosswalkOrder(job.policy.Order) {
			return c.advanceEmptyOrderStep(ctx, show, job, -1, 0)
		}
		job.advance(-1, 0)
		return c.publishCommittedCrosswalk(c.bindOrderAccount(ctx, c.metadataSources.Get(job.policy.Order.Source)), show, job.policy.Order)
	}
}

func (c *Catalog) advanceEmptyOrderStep(ctx context.Context, show *core.Title, job *orderJob, phase, before int) error {
	job.advance(phase, before)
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
			query += ` ORDER BY CASE WHEN t.season>0 AND t.released_ts<=? AND t.detail=0 THEN 0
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
			if season.fetched <= 0 {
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
			if err == nil && (policy.Override != job.policy.Override || policy.LibraryDefault != job.policy.LibraryDefault ||
				policy.LibraryID != job.policy.LibraryID || metadataScope(c.metadataSources.Get(core.MetadataPlex)) != job.plexScope ||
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

// RecordOrderPolicyChange invalidates the old and new scopes in the policy
// transaction, including jobs that have not yet published a selection.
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
	if _, err := tx.ExecContext(ctx, `UPDATE catalog_order_policy_version SET version=version+1 WHERE id=1`); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO catalog_order_publication_jobs(show_key,position)
 SELECT t.key,? FROM catalog_titles t WHERE t.type='show' AND t.manual_type<>'show' AND (`+strings.Join(where, " OR ")+`) ORDER BY t.key
 ON CONFLICT(show_key) DO UPDATE SET generation=catalog_order_publication_jobs.generation+1,
 position=excluded.position,phase=0,before_season=2147483647,priority_season=-1,failures=0,eligible_at=0`, args...)
	return err
}

// QueueOrderProviderChanges re-evaluates published selections, overrides and
// failed policy attempts on a provider/fallback edit. A default-policy edit
// also affects pre-upgrade shows with only a manifest.
func (c *Catalog) QueueOrderProviderChanges(ctx context.Context, providers ...core.MetadataSourceID) error {
	resolved, overrides, args := "", "", []any{c.now().UnixNano()}
	if len(providers) > 0 {
		marks := strings.TrimSuffix(strings.Repeat("?,", len(providers)), ",")
		overrides = " WHERE provider IN (" + marks + ")"
		resolved = overrides + " OR primary_provider IN (" + marks + ")"
		for range 3 {
			for _, p := range providers {
				args = append(args, string(p))
			}
		}
	}
	// Fallback changes can affect a show whose preferred source is unchanged.
	legacy := ""
	if len(providers) == 0 {
		legacy = ` UNION SELECT m.show_key FROM catalog_order_manifest m
 WHERE NOT EXISTS (SELECT 1 FROM catalog_resolved_order r WHERE r.show_key=m.show_key)`
	}
	_, err := c.db.ExecContext(ctx, `INSERT INTO catalog_order_publication_jobs(show_key,position)
 SELECT show_key,? FROM (SELECT show_key FROM catalog_resolved_order`+resolved+`
 UNION SELECT show_key FROM catalog_episode_order`+overrides+`
 UNION SELECT show_key FROM catalog_order_publication_jobs WHERE phase>=0`+legacy+`) affected WHERE 1=1
 ON CONFLICT(show_key) DO UPDATE SET generation=catalog_order_publication_jobs.generation+1,
 position=excluded.position, phase=0,before_season=`+strconv.Itoa(firstOrderJobSeason)+`,priority_season=-1,failures=0,eligible_at=0`, args...)
	if err == nil {
		c.WakeOrderPublication()
	}
	return err
}
