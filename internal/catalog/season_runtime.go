package catalog

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// StoredSeasonEpisodeCount reads the requested season's catalogue size without
// asking a metadata provider or loading the show's episode details.
func (c *Catalog) StoredSeasonEpisodeCount(ctx context.Context, t *core.Title) (int, error) {
	show := t.EpisodeShowKey()
	if show == 0 {
		return 0, nil
	}
	order := t.EpisodeOrder.Normalized()
	ctx = c.bindOrderAccount(ctx, c.metadataSources.Get(order.Source))
	if err := c.checkOrderAccount(ctx, order.Source); err != nil {
		return 0, nil
	}
	var count int
	err := c.db.QueryRowContext(ctx, `
SELECT COALESCE(
  (SELECT s.episode_count FROM catalog_order_seasons s
   JOIN catalog_order_manifest m USING(show_key,provider,order_kind)
   WHERE s.show_key=? AND s.provider=? AND s.order_kind=? AND s.season=? AND s.episode_count>0 AND m.account_scope=?),
  (SELECT MAX(child_count) FROM catalog_titles
   WHERE show_key=? AND season=? AND type='season' AND child_count>0 AND ?<>0),
  (SELECT COUNT(*) FROM catalog_titles
   WHERE show_key=? AND season=? AND type='episode' AND ?<>0)
)`, show, order.Source, order.Kind, t.Season, orderAccountScope(ctx),
		show, t.Season, store.BoolInt(order == tmdbAired),
		show, t.Season, store.BoolInt(order == tmdbAired)).Scan(&count)
	if c.checkOrderAccount(ctx, order.Source) != nil {
		return 0, nil
	}
	return count, err
}
