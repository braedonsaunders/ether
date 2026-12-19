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
}

type orderJob struct {
	show         core.RatingKey
	generation   int64
	phase        int
	before       int
	priority     int
	nextPriority int
	policy       EffectiveEpisodeOrder
	candidates   []core.EpisodeOrder
	plexScope    string
}

type orderJobKey struct{}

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
	if c.orderPublicationWake.Load() == nil {
		return nil
	}
	if err := c.recordOrderPublication(ctx, c.db, keys); err != nil {
		return err
	}
	c.WakeOrderPublication()
	return nil
}

// RecordOrderPublication commits the job alongside the originating write.
// WakeOrderPublication is called only after that transaction commits.
func (c *Catalog) RecordOrderPublication(ctx context.Context, tx *sql.Tx, keys ...core.RatingKey) error {
	if c == nil || c.orderPublicationWake.Load() == nil {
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
 position=excluded.position, phase=0, before_season=2147483647, priority_season=-1, failures=0`, args...)
		args = args[:0]
		return err
	}
	now := c.now().UnixNano()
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
	for ctx.Err() == nil {
		job := orderJob{}
		err := c.db.QueryRowContext(ctx, `SELECT show_key,generation,phase,before_season,priority_season
 FROM catalog_order_publication_jobs WHERE failures<3 AND phase>=0 ORDER BY position,show_key LIMIT 1`).
			Scan(&job.show, &job.generation, &job.phase, &job.before, &job.priority)
		if err == nil {
			err = c.runOrderJob(ctx, job)
			if err == nil {
				continue
			}
		}
		if ctx.Err() == nil && !errors.Is(err, sql.ErrNoRows) {
			c.log.Warn("catalog: episode order queue", "err", err)
		}
		select {
		case <-ctx.Done():
		case <-wake:
		}
	}
}

func (c *Catalog) runOrderJob(ctx context.Context, job orderJob) error {
	job.nextPriority = job.priority
	phase, before, err := c.publishOrderJobStep(ctx, &job)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	switch {
	case errors.Is(err, core.ErrNotFound) || (err == nil && phase < 0):
		_, err = c.db.ExecContext(ctx, `UPDATE catalog_order_publication_jobs SET phase=-1 WHERE show_key=? AND generation=? AND phase=? AND before_season=? AND priority_season=?`, job.show, job.generation, job.phase, job.before, job.priority)
	case err != nil:
		c.log.Debug("catalog: episode order still pending", "show", job.show, "phase", job.phase, "err", err)
		_, err = c.db.ExecContext(ctx, `UPDATE catalog_order_publication_jobs SET failures=failures+1,position=?
 WHERE show_key=? AND generation=? AND phase=? AND before_season=? AND priority_season=?`, c.now().UnixNano(), job.show, job.generation, job.phase, job.before, job.priority)
	default:
		if phase != job.phase {
			job.nextPriority = -1
		}
		_, err = c.db.ExecContext(ctx, `UPDATE catalog_order_publication_jobs SET phase=?,before_season=?,priority_season=?,failures=0,position=?
 WHERE show_key=? AND generation=? AND phase=? AND before_season=? AND priority_season=?`, phase, before, job.nextPriority, c.now().UnixNano(), job.show, job.generation, job.phase, job.before, job.priority)
	}
	return err
}

const firstOrderJobSeason = 2147483647

func (c *Catalog) publishOrderJobStep(ctx context.Context, job *orderJob) (int, int, error) {
	show, err := c.storedTitle(ctx, job.show)
	if err != nil || show.Type != core.TypeShow || show.ManualType == "show" {
		return -1, 0, err
	}
	job.policy, err = c.episodeOrderPolicy(ctx, show)
	if err != nil {
		return 0, 0, err
	}
	job.candidates = c.orderCandidates(job.policy.Override, job.policy.LibraryDefault)
	job.plexScope = metadataScope(c.metadataSources.Get(core.MetadataPlex))
	ctx = context.WithValue(core.WithMetadataRefresh(ctx), orderJobKey{}, job)
	named := c.metadataSources.Get(core.MetadataTVDB)
	switch job.phase {
	case 0:
		if len(job.candidates) == 0 {
			return -1, 0, c.withdrawOrderJob(ctx, show)
		}
		ctx = context.WithValue(ctx, expectedOrderOverrideKey{}, job.policy.Override)
		return 1, firstOrderJobSeason, c.refreshSelectedOrder(ctx, show, job.policy.Override, job.policy.LibraryDefault, false)
	case 1:
		more, cursor, err := c.publishOrderJobSeason(ctx, show, job.policy.Order, job)
		if more || err != nil {
			return 1, cursor, err
		}
		return 2, firstOrderJobSeason, nil
	case 2:
		if named == nil || !named.Configured() || job.policy.Order == tvdbAired {
			return 4, 0, nil
		}
		ref, err := c.resolveProviderShow(ctx, show, named, false)
		if errors.Is(err, core.ErrNotFound) || errors.Is(err, core.ErrMetadataIdentity) {
			return 4, 0, nil
		}
		if err != nil {
			return 0, 0, err
		}
		return 3, firstOrderJobSeason, c.refreshOrderManifest(context.WithValue(ctx, publishedShowRefKey{}, ref), show, tvdbAired, named)
	case 3:
		more, cursor, err := c.publishOrderJobSeason(ctx, show, tvdbAired, job)
		if more || err != nil {
			return 3, cursor, err
		}
		return 4, 0, nil
	default:
		return -1, 0, c.publishCommittedCrosswalk(c.bindOrderAccount(ctx, c.metadataSources.Get(job.policy.Order.Source)), show, job.policy.Order)
	}
}

func (c *Catalog) publishOrderJobSeason(ctx context.Context, show *core.Title, order core.EpisodeOrder, job *orderJob) (bool, int, error) {
	if order.Source == "" {
		return false, 0, nil
	}
	first := job.before == firstOrderJobSeason && job.priority == -1
	next := func(season int) int {
		if first {
			job.nextPriority = season
			return firstOrderJobSeason
		}
		return season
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
			return false, 0, nil
		}
		if err != nil {
			return false, 0, err
		}
		client := c.tmdb()
		if client == nil || !c.TMDBConfigured() {
			return false, 0, core.ErrNotAvailable
		}
		fetch := client.SeasonDetails
		if fresh, ok := client.(interface {
			SeasonDetailsFresh(context.Context, int64, int) (*tmdb.SeasonDetails, error)
		}); ok {
			fetch = fresh.SeasonDetailsFresh
		}
		details, err := fetch(ctx, show.IDs.TMDB, season)
		if err != nil {
			return false, 0, err
		}
		if details == nil || details.SeasonNumber != season {
			return false, 0, core.ErrMetadataIdentity
		}
		return true, next(season), c.storeSeasonDetails(ctx, show, details, false)
	}
	source := c.metadataSources.Get(order.Source)
	if source == nil || !source.Configured() {
		return false, 0, core.ErrNotAvailable
	}
	ctx = c.bindOrderAccount(ctx, source)
	seasons, _, err := c.orderManifest(ctx, show.Key, order)
	if err != nil {
		return false, 0, err
	}
	if season, found := nextOrderJobSeason(seasons, job, c.now(), first); found {
		ref, err := c.resolveProviderShow(ctx, show, source, false)
		if err != nil {
			return false, 0, err
		}
		return true, next(season.Season), c.refreshOrderSeason(ctx, show, order, season, source, ref)
	}
	return false, 0, nil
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
				err = core.ErrNotAvailable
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
	// A no-op update locks the same row used by enqueue on both backends.
	result, err := tx.ExecContext(ctx, `UPDATE catalog_order_publication_jobs SET generation=generation
 WHERE show_key=? AND generation=? AND phase=? AND before_season=? AND priority_season=?`,
		job.show, job.generation, job.phase, job.before, job.priority)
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

// QueueOrderPolicyChanges scans a specific committed library scope, queuing
// only shows whose requested source differs from the published policy. It is
// also used for the one-time upgrade of pre-policy publications.
func (c *Catalog) QueueOrderPolicyChanges(ctx context.Context, q core.BrowseQuery) error {
	q.Limit, q.Sort, q.NoTotal, q.Filter.Type = 200, core.SortKey, true, core.TypeShow
	for {
		page, err := c.Browse(WithPublishedMetadata(ctx), q)
		if err != nil || len(page.Items) == 0 {
			return err
		}
		var keys []core.RatingKey
		for i := range page.Items {
			show := &page.Items[i]
			if show.ManualType == "show" {
				continue
			}
			policy, err := c.episodeOrderPolicy(ctx, show)
			if err != nil {
				return err
			}
			var published core.EpisodeOrder
			err = c.db.QueryRowContext(ctx, `SELECT primary_provider,primary_kind FROM catalog_resolved_order WHERE show_key=?`, show.Key).
				Scan(&published.Source, &published.Kind)
			if errors.Is(err, sql.ErrNoRows) && policy.LibraryDefault == tmdbAired && policy.Order == tmdbAired {
				continue
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if published != policy.LibraryDefault {
				keys = append(keys, show.Key)
			}
		}
		if err := c.QueueOrderPublication(ctx, keys...); err != nil {
			return err
		}
		q.AfterKey = page.Items[len(page.Items)-1].Key
	}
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
 position=excluded.position, phase=0,before_season=`+strconv.Itoa(firstOrderJobSeason)+`,priority_season=-1,failures=0`, args...)
	if err == nil {
		c.WakeOrderPublication()
	}
	return err
}
