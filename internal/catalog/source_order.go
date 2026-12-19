package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

func init() {
	store.Register("catalog", 81, `
CREATE TABLE catalog_episode_order (
 show_key INTEGER PRIMARY KEY,
 provider TEXT NOT NULL,
 order_kind TEXT NOT NULL
);
CREATE TABLE catalog_order_manifest (
 show_key INTEGER NOT NULL,
 provider TEXT NOT NULL,
 order_kind TEXT NOT NULL,
 fetched_at INTEGER NOT NULL,
 PRIMARY KEY(show_key,provider,order_kind)
);
CREATE TABLE catalog_order_seasons (
 show_key INTEGER NOT NULL,
 provider TEXT NOT NULL,
 order_kind TEXT NOT NULL,
 season INTEGER NOT NULL,
 season_key INTEGER NOT NULL,
 title TEXT NOT NULL,
 summary TEXT NOT NULL,
 poster TEXT NOT NULL,
 air_date TEXT NOT NULL,
 episode_count INTEGER NOT NULL,
 fetched_at INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(show_key,provider,order_kind,season)
);
CREATE INDEX catalog_order_seasons_key ON catalog_order_seasons(season_key,provider,order_kind);
CREATE TABLE catalog_order_episodes (
 show_key INTEGER NOT NULL,
 provider TEXT NOT NULL,
 order_kind TEXT NOT NULL,
 season INTEGER NOT NULL,
 episode INTEGER NOT NULL,
 episode_key INTEGER NOT NULL,
 absolute INTEGER NOT NULL,
 air_date TEXT NOT NULL,
 PRIMARY KEY(show_key,provider,order_kind,season,episode),
 UNIQUE(show_key,provider,order_kind,episode_key)
);
CREATE INDEX catalog_order_episodes_key ON catalog_order_episodes(episode_key,provider,order_kind);
CREATE INDEX catalog_order_episodes_date ON catalog_order_episodes(show_key,provider,order_kind,air_date);
`)
}

func init() {
	store.Register("catalog", 83, `
ALTER TABLE catalog_order_episodes ADD COLUMN title TEXT NOT NULL DEFAULT '';
ALTER TABLE catalog_order_episodes ADD COLUMN summary TEXT NOT NULL DEFAULT '';
ALTER TABLE catalog_order_episodes ADD COLUMN still TEXT NOT NULL DEFAULT '';
ALTER TABLE catalog_order_episodes ADD COLUMN runtime_min INTEGER NOT NULL DEFAULT 0;
ALTER TABLE catalog_order_seasons ADD COLUMN provider_id TEXT NOT NULL DEFAULT '';
`)
}

func init() {
	store.Register("catalog", 84, `
CREATE TABLE catalog_episode_provider_air (
 key INTEGER PRIMARY KEY,
 air_ts INTEGER NOT NULL
);`)
}

var tmdbAired = core.EpisodeOrder{Source: core.MetadataTMDB, Kind: core.OrderAired}

func init() {
	const component = "catalog_order_coordinate_seek"
	store.RegisterAfterVersion(component, 1, "catalog", 81)
	store.Register(component, 1, `CREATE INDEX IF NOT EXISTS catalog_order_episode_coordinates ON catalog_order_episodes(show_key,provider,order_kind,episode_key,season);`)
	store.RegisterDialect(component, 1, store.Postgres, `CREATE INDEX IF NOT EXISTS catalog_order_episode_coordinates ON catalog_order_episodes(show_key,provider,order_kind,episode_key) INCLUDE (season);`)
}

type EffectiveEpisodeOrder struct {
	Order          core.EpisodeOrder
	Override       core.EpisodeOrder
	LibraryDefault core.EpisodeOrder
	LibraryID      core.LibraryID
	LibraryName    string
}

type orderDefaultLoader func(context.Context, *core.Title) (EffectiveEpisodeOrder, error)

func (c *Catalog) SetEpisodeOrderDefault(load func(context.Context, *core.Title) (EffectiveEpisodeOrder, error)) {
	if load == nil {
		c.episodeOrderDefault.Store(nil)
		return
	}
	fn := orderDefaultLoader(load)
	c.episodeOrderDefault.Store(&fn)
}

type orderBatchDefaultLoader func(context.Context, []core.Title) (map[core.RatingKey]EffectiveEpisodeOrder, error)

func (c *Catalog) SetEpisodeOrderBatchDefault(load func(context.Context, []core.Title) (map[core.RatingKey]EffectiveEpisodeOrder, error)) {
	if load == nil {
		c.episodeOrderBatchDefault.Store(nil)
		return
	}
	fn := orderBatchDefaultLoader(load)
	c.episodeOrderBatchDefault.Store(&fn)
}

func (c *Catalog) canProjectAlternateOrders() bool {
	return c.hasEpisodeLayouts.Load() || store.DialectOf(c.db) == store.Postgres
}

type metadataGroupLoader func(context.Context, int64, string) (*tmdb.EpisodeGroup, error)

func (c *Catalog) SetMetadataEpisodeGroup(load func(context.Context, int64, string) (*tmdb.EpisodeGroup, error)) {
	if load == nil {
		c.episodeGroupLoader.Store(nil)
		return
	}
	fn := metadataGroupLoader(load)
	c.episodeGroupLoader.Store(&fn)
}

func (c *Catalog) metadataEpisodeGroup(ctx context.Context, id int64, group string) (*tmdb.EpisodeGroup, error) {
	if load := c.episodeGroupLoader.Load(); load != nil {
		return (*load)(ctx, id, group)
	}
	return nil, core.ErrUnsupported
}

func (c *Catalog) EffectiveEpisodeOrder(ctx context.Context, show core.RatingKey) (EffectiveEpisodeOrder, error) {
	if show.Kind() != core.KindShow {
		return EffectiveEpisodeOrder{}, core.ErrNotFound
	}
	t, err := c.storedTitle(ctx, show)
	if err != nil {
		return EffectiveEpisodeOrder{}, err
	}
	return c.episodeOrderPolicy(ctx, t)
}

// effectiveEpisodeOrder reads the committed choice without probing libraries.
func (c *Catalog) effectiveEpisodeOrder(ctx context.Context, show *core.Title) (EffectiveEpisodeOrder, error) {
	if show.ManualType == "show" {
		return EffectiveEpisodeOrder{Order: manualAired, LibraryDefault: manualAired}, nil
	}
	type publication struct {
		override  core.EpisodeOrder
		effective string
	}
	claim := metadataScope(c.metadataSources.Get(core.MetadataPlex))
	key := fmt.Sprintf("catalog:order-choice:%p:%d:%d:%s", c, c.writeGen.Load(), show.Key, claim)
	choice, err := reqmemo.Do(ctx, key, func() (publication, error) {
		var row publication
		err := store.ScanRead(ctx, c.metadataReader(ctx), `SELECT COALESCE(o.provider,''),COALESCE(o.order_kind,''),`+
			c.selectedOrderValueSQL("t.key")+` FROM catalog_titles t LEFT JOIN catalog_episode_order o ON o.show_key=t.key WHERE t.key=?`,
			[]any{show.Key}, &row.override.Source, &row.override.Kind, &row.effective)
		if errors.Is(err, sql.ErrNoRows) {
			err = nil
		}
		return row, err
	})
	if claim != metadataScope(c.metadataSources.Get(core.MetadataPlex)) {
		return EffectiveEpisodeOrder{}, core.ErrNotAvailable
	}
	out := EffectiveEpisodeOrder{Override: choice.override, Order: parsePublishedOrder(choice.effective)}
	return out, err
}

// Only owner provenance and explicit refresh need the requested library policy.
func (c *Catalog) episodeOrderPolicy(ctx context.Context, show *core.Title) (EffectiveEpisodeOrder, error) {
	out, err := c.effectiveEpisodeOrder(ctx, show)
	if err != nil || show.ManualType == "show" {
		return out, err
	}
	policy, err := c.episodeLibraryDefault(ctx, show)
	policy.Override, policy.Order = out.Override, out.Order
	return policy, err
}

func (c *Catalog) episodeLibraryDefault(ctx context.Context, show *core.Title) (EffectiveEpisodeOrder, error) {
	if show.ManualType == "show" {
		return EffectiveEpisodeOrder{Order: manualAired, LibraryDefault: manualAired}, nil
	}
	var selected EffectiveEpisodeOrder
	if load := c.episodeOrderDefault.Load(); load != nil && ctx.Value(resolvingEpisodeDefault{}) == nil {
		var err error
		selected, err = (*load)(context.WithValue(ctx, resolvingEpisodeDefault{}, true), show)
		if err != nil {
			return selected, err
		}
	}
	return c.normalizeLibraryEpisodeOrder(show, selected), nil
}

func (c *Catalog) normalizeLibraryEpisodeOrder(show *core.Title, selected EffectiveEpisodeOrder) EffectiveEpisodeOrder {
	if show.ManualType == "show" {
		selected.LibraryDefault = manualAired
		return selected
	}
	if selected.LibraryDefault.Source == "" {
		selected.LibraryDefault = selected.Order
	}
	if selected.LibraryDefault.Source == "" {
		if candidates := c.orderCandidates(core.EpisodeOrder{}, core.EpisodeOrder{}); len(candidates) != 0 {
			selected.LibraryDefault = candidates[0]
		}
	}
	return selected
}

func (c *Catalog) SetEpisodeOrder(ctx context.Context, show core.RatingKey, order core.EpisodeOrder) error {
	if show.Kind() != core.KindShow {
		return core.ErrNotFound
	}
	t, err := c.storedTitle(ctx, show)
	if err != nil {
		return err
	}
	if t.ManualType == "show" {
		return core.ErrUnsupported
	}
	source := c.metadataSources.Get(order.Source)
	if order.Source != "" && (source == nil || !source.Configured() || !validSourceOrder(source, order.Kind)) {
		return core.ErrUnsupported
	}
	cfg, err := c.episodeLibraryDefault(ctx, t)
	if err != nil {
		return err
	}
	ctx = context.WithValue(ctx, editOrderOverrideKey{}, order)
	err = c.refreshSelectedOrder(ctx, t, order, cfg.LibraryDefault, false)
	if err == nil {
		return c.QueueOrderPublication(ctx, show)
	}
	if order.Source != "" || !errors.Is(err, core.ErrNotAvailable) {
		return err
	}
	// Clearing a setting must work even when no provider can refresh.
	// Only the saved preference and obsolete selection are withdrawn.
	tx, err := c.beginOrderWrite(ctx, show)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := writeOrderSelection(ctx, tx, show, core.EpisodeOrder{}); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_resolved_order WHERE show_key=?`, show); err != nil {
		return err
	}
	if err := c.commitOrderWrite(tx); err != nil {
		return err
	}
	return c.QueueOrderPublication(ctx, show)
}

func validSourceOrder(source core.MetadataSource, kind string) bool {
	for _, supported := range source.Capabilities().EpisodeOrders {
		if kind != "" && (supported == kind || supported == "group:*" && len(kind) > len("group:") && len(kind) <= 128 && strings.HasPrefix(kind, "group:")) {
			return true
		}
	}
	return false
}
