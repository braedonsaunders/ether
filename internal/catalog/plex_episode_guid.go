package catalog

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

var plexAired = core.EpisodeOrder{Source: core.MetadataPlex, Kind: core.OrderAired}

func init() {
	store.Register("catalog", 117, `
ALTER TABLE catalog_order_episodes ADD COLUMN provider_id TEXT NOT NULL DEFAULT '';
UPDATE catalog_order_episodes AS e SET provider_id=COALESCE((
 SELECT CASE WHEN COUNT(*)=1 THEN MIN(SUBSTR(i.provider_id,LENGTH(m.account_scope)+2)) ELSE '' END
 FROM catalog_order_manifest m JOIN catalog_identity i
 ON i.key=e.episode_key AND i.kind=4 AND i.provider='plex' AND i.provider_id LIKE m.account_scope||'/plex://episode/%'
 WHERE m.show_key=e.show_key AND m.provider=e.provider AND m.order_kind=e.order_kind AND m.account_scope<>''
),'') WHERE e.provider='plex';
CREATE INDEX catalog_order_plex_episode_guid ON catalog_order_episodes(provider_id,episode_key) WHERE provider='plex' AND provider_id<>'';
`)
}

func (c *Catalog) plexEpisodeGUIDSQL() string {
	return ` FROM catalog_order_episodes e JOIN catalog_order_manifest m USING(show_key,provider,order_kind)
 JOIN catalog_order_seasons s USING(show_key,provider,order_kind,season)
 JOIN catalog_titles t ON t.key=e.episode_key
 JOIN catalog_identity i ON i.key=e.episode_key AND i.kind=4 AND i.provider=e.provider
   AND i.provider_id=m.account_scope||'/'||e.provider_id
 WHERE e.provider='plex' AND e.order_kind='aired' AND e.provider_id<>'' AND m.account_scope=?
 AND s.fetched_at>0 AND ` + c.effectiveChildSQL("t", true, "")
}

// PublishedPlexEpisodeKey uses exactly the named identity bound by the
// scoped publisher, and requires that it still belong to the active tree.
func (c *Catalog) PublishedPlexEpisodeKey(ctx context.Context, guid string) (core.RatingKey, error) {
	source := c.metadataSources.Get(core.MetadataPlex)
	ctx = c.bindOrderAccount(ctx, source)
	if c.checkOrderAccount(ctx, core.MetadataPlex) != nil {
		return 0, core.ErrNotFound
	}
	var key core.RatingKey
	err := c.metadataReader(ctx).QueryRowContext(ctx, `SELECT e.episode_key`+c.plexEpisodeGUIDSQL()+` AND e.provider_id=?`, orderAccountScope(ctx), guid).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) || c.checkOrderAccount(ctx, core.MetadataPlex) != nil {
		return 0, core.ErrNotFound
	}
	return key, err
}

func (c *Catalog) PublishedPlexEpisodeGUIDs(ctx context.Context, keys []core.RatingKey) map[core.RatingKey]string {
	out := make(map[core.RatingKey]string)
	source := c.metadataSources.Get(core.MetadataPlex)
	ctx = c.bindOrderAccount(ctx, source)
	if len(keys) == 0 || c.checkOrderAccount(ctx, core.MetadataPlex) != nil {
		return out
	}
	member, args := c.keyMembership("e.episode_key", false, keys)
	rows, err := c.metadataReader(ctx).QueryContext(ctx, `SELECT e.episode_key,e.provider_id`+c.plexEpisodeGUIDSQL()+` AND `+member,
		append([]any{orderAccountScope(ctx)}, args...)...)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var guid string
		if rows.Scan(&key, &guid) != nil {
			return nil
		}
		out[key] = guid
	}
	if rows.Err() != nil || c.checkOrderAccount(ctx, core.MetadataPlex) != nil {
		return nil
	}
	return out
}

// PublishPlexEpisodeGUID is a background write. A season number can guide
// which provider payload to fetch; only the publisher's matching of episode
// identities can associate any of its GUIDs with active keys.
func (c *Catalog) PublishPlexEpisodeGUID(ctx context.Context, key core.RatingKey) (string, error) {
	if guid := c.PublishedPlexEpisodeGUIDs(ctx, []core.RatingKey{key})[key]; guid != "" {
		return guid, nil
	}
	if core.PublishedMetadata(ctx) {
		return "", core.ErrNotFound
	}
	active, err := c.IsPublishedChild(ctx, key)
	if err != nil || !active {
		return "", err
	}
	episode, err := c.CachedTitle(ctx, key)
	if err != nil || episode.Type != core.TypeEpisode {
		return "", err
	}
	show, err := c.storedTitle(ctx, episode.ShowKey)
	if err != nil {
		return "", err
	}
	source := c.metadataSources.Get(core.MetadataPlex)
	ctx = c.bindOrderAccount(ctx, source)
	if err := c.checkOrderAccount(ctx, core.MetadataPlex); err != nil {
		return "", err
	}
	effective, err := c.effectiveEpisodeOrder(ctx, show)
	if err != nil || effective.Order == plexAired {
		return "", err // the order publication worker owns the active Plex tree
	}
	_, err = c.orderFlights.Do(ctx, orderFetchKey{show.Key, plexAired, episode.Season}, func(ctx context.Context) (struct{}, error) {
		var done struct{}
		ref, err := c.resolveProviderShow(ctx, show, source, false)
		if err != nil {
			return done, err
		}
		ctx = context.WithValue(ctx, publishedShowRefKey{}, ref)
		seasons, stamp, err := c.orderManifest(ctx, show.Key, plexAired)
		if err != nil {
			return done, err
		}
		if stamp == 0 {
			if err := c.refreshOrderManifest(ctx, show, plexAired, source); err != nil {
				return done, err
			}
			seasons, _, err = c.orderManifest(ctx, show.Key, plexAired)
			if err != nil {
				return done, err
			}
		}
		for _, season := range seasons {
			if season.Season == episode.Season && season.fetched <= 0 {
				return done, c.refreshOrderSeason(ctx, show, plexAired, season, source, ref)
			}
		}
		return done, nil
	})
	if err != nil {
		return "", err
	}
	return c.PublishedPlexEpisodeGUIDs(ctx, []core.RatingKey{key})[key], nil
}

// PublishedPlexShowKey also accepts show identities verified by the scoped
// publisher, without copying them into the frontend GUID cache.
func (c *Catalog) PublishedPlexShowKey(ctx context.Context, guid string) (core.RatingKey, error) {
	source := c.metadataSources.Get(core.MetadataPlex)
	ctx = c.bindOrderAccount(ctx, source)
	if c.checkOrderAccount(ctx, core.MetadataPlex) != nil {
		return 0, core.ErrNotFound
	}
	key, err := sourceIdentity(ctx, c.metadataReader(ctx), core.KindShow, core.MetadataPlex, scopedProviderID(ctx, core.MetadataPlex, guid))
	if errors.Is(err, sql.ErrNoRows) || c.checkOrderAccount(ctx, core.MetadataPlex) != nil || !strings.HasPrefix(guid, "plex://show/") {
		return 0, core.ErrNotFound
	}
	return key, err
}
