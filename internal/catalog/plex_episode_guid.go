package catalog

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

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

// A published episode GUID is the named identity the scoped publisher bound,
// joined to the show's active membership. That binding stays proven while
// its season is being read again, so no fetch stamp is consulted.
func (c *Catalog) plexEpisodeGUIDSQL() string {
	return ` FROM catalog_order_episodes e JOIN catalog_order_manifest m USING(show_key,provider,order_kind)
 JOIN catalog_titles t ON t.key=e.episode_key
 JOIN catalog_identity i ON i.key=e.episode_key AND i.kind=4 AND i.provider=e.provider
   AND i.provider_id=m.account_scope||'/'||e.provider_id
 WHERE e.provider='plex' AND e.order_kind='aired' AND e.provider_id<>'' AND m.account_scope=?
 AND ` + c.effectiveChildSQL("t", true, "")
}

// PublishedPlexEpisodeKey uses exactly the named identity bound by the
// scoped publisher, and requires that it still belong to the active tree.
// Two active keys under one GUID identify neither.
func (c *Catalog) PublishedPlexEpisodeKey(ctx context.Context, guid string) (core.RatingKey, error) {
	source := c.metadataSources.Get(core.MetadataPlex)
	ctx = c.bindOrderAccount(ctx, source)
	if c.checkOrderAccount(ctx, core.MetadataPlex) != nil {
		return 0, core.ErrNotFound
	}
	rows, err := c.metadataReader(ctx).QueryContext(ctx, `SELECT DISTINCT e.episode_key`+c.plexEpisodeGUIDSQL()+` AND e.provider_id=? LIMIT 2`, orderAccountScope(ctx), guid)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var keys []core.RatingKey
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return 0, err
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	switch {
	case len(keys) == 0 || c.checkOrderAccount(ctx, core.MetadataPlex) != nil:
		return 0, core.ErrNotFound
	case len(keys) > 1:
		return 0, ErrWatchIdentityAmbiguous
	}
	return keys[0], nil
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

// PlexEpisodeGUID is one published episode identity.
type PlexEpisodeGUID struct {
	Key  core.RatingKey
	GUID string
}

// PublishedPlexShowEpisodes pages a show's published episode identities in
// key order, for the watch import.
func (c *Catalog) PublishedPlexShowEpisodes(ctx context.Context, show, after core.RatingKey, limit int) ([]PlexEpisodeGUID, error) {
	source := c.metadataSources.Get(core.MetadataPlex)
	ctx = c.bindOrderAccount(ctx, source)
	if show.Kind() != core.KindShow || limit <= 0 || c.checkOrderAccount(ctx, core.MetadataPlex) != nil {
		return nil, nil
	}
	rows, err := c.metadataReader(ctx).QueryContext(ctx, `SELECT e.episode_key,e.provider_id`+c.plexEpisodeGUIDSQL()+
		` AND e.show_key=? AND e.episode_key>? ORDER BY e.episode_key LIMIT ?`, orderAccountScope(ctx), show, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PlexEpisodeGUID
	for rows.Next() {
		var row PlexEpisodeGUID
		if err := rows.Scan(&row.Key, &row.GUID); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil || c.checkOrderAccount(ctx, core.MetadataPlex) != nil {
		return nil, err
	}
	return out, nil
}

// PublishPlexEpisodeGUID serves the play-state export, which is a write. It
// returns the GUID the publication job has committed. For an active episode
// that has none it asks that job for the show's Plex layout and reports the
// GUID as not found until the job commits it; Plex is never read here, and
// never because something was listed or opened.
func (c *Catalog) PublishPlexEpisodeGUID(ctx context.Context, key core.RatingKey) (string, error) {
	if guid := c.PublishedPlexEpisodeGUIDs(ctx, []core.RatingKey{key})[key]; guid != "" {
		return guid, nil
	}
	if core.PublishedMetadata(ctx) {
		return "", core.ErrNotFound
	}
	active, err := c.IsPublishedChild(ctx, key)
	if err != nil {
		return "", err
	}
	if !active {
		return "", core.ErrNotFound
	}
	episode, err := c.CachedTitle(ctx, key)
	if err != nil {
		return "", err
	}
	if episode.Type != core.TypeEpisode {
		return "", core.ErrNotFound
	}
	if err := c.RequestPlexEpisodeIdentity(ctx, episode.ShowKey, true); err != nil {
		return "", err
	}
	return "", core.ErrNotFound
}

// A show whose requested Plex layout still lacks an episode being exported
// is read again at most this often.
const plexIdentityRetry = time.Hour

// RequestPlexEpisodeIdentity records that a show's Plex-named episodes are
// wanted because its play state is exchanged with Plex. Only those write
// paths call it. It queues the publication job and never reads Plex itself.
// The request is durable: once made, every later refresh of the show
// republishes its Plex layout. retry asks again for a show whose finished
// layout did not cover an episode, no more than once per plexIdentityRetry.
func (c *Catalog) RequestPlexEpisodeIdentity(ctx context.Context, show core.RatingKey, retry bool) error {
	plex := c.metadataSources.Get(core.MetadataPlex)
	if show.Kind() != core.KindShow || plex == nil || !plex.Configured() || metadataScope(plex) == "" {
		return nil
	}
	now := c.now()
	var wanted, phase int
	var active int64
	err := c.db.QueryRowContext(ctx, `SELECT plex_identity,phase,position FROM catalog_order_publication_jobs WHERE show_key=?`, show).
		Scan(&wanted, &phase, &active)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if wanted != 0 && (phase >= 0 || !retry || now.Sub(time.Unix(0, active)) < plexIdentityRetry) {
		return nil
	}
	// A finished job resumes at the Plex layout. One still running keeps its
	// cursor; the new generation makes its current step read the request.
	idle := `catalog_order_publication_jobs.phase<0`
	keep := func(column, value string) string {
		return column + `=CASE WHEN ` + idle + ` THEN ` + value + ` ELSE catalog_order_publication_jobs.` + column + ` END`
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_order_publication_jobs(show_key,position,refresh,plex_identity,phase) VALUES(?,?,0,1,?)
 ON CONFLICT(show_key) DO UPDATE SET plex_identity=1,generation=catalog_order_publication_jobs.generation+1,`+
		keep("position", "excluded.position")+`,`+keep("phase", "excluded.phase")+`,`+keep("before_season", "2147483647")+`,`+
		keep("priority_season", "-1")+`,`+keep("failures", "0")+`,`+keep("eligible_at", "0"), show, now.UnixNano(), orderPhasePlex); err != nil {
		return err
	}
	c.WakeOrderPublication()
	return nil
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
