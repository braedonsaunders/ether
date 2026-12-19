package catalog

import (
	"context"
	"database/sql"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
)

// WatchEpisode identifies a remote observation. Coordinates may only be used
// without an identity match when the remote and selected numbering agree.
type WatchEpisode struct {
	IDs            core.IDs
	PlexGUID       string
	Title, AirDate string
	Number         core.EpisodeNumber
	Order          core.EpisodeOrder
}

type watchEpisodeBatchKey struct{}

type watchEpisodeLayout struct {
	show   *core.Title
	layout EpisodeLayout
	plex   map[string]core.RatingKey
}

// WithWatchEpisodeBatch memoizes only the shows referenced by one sequential
// sync batch. The fixed cap also bounds memory during PMS inventory walks.
func WithWatchEpisodeBatch(ctx context.Context) context.Context {
	return context.WithValue(ctx, watchEpisodeBatchKey{}, make(map[core.RatingKey]watchEpisodeLayout))
}

func (c *Catalog) watchEpisodeLayout(ctx context.Context, key core.RatingKey) (watchEpisodeLayout, error) {
	batch, _ := ctx.Value(watchEpisodeBatchKey{}).(map[core.RatingKey]watchEpisodeLayout)
	if found, ok := batch[key]; ok {
		return found, nil
	}
	show, err := c.storedTitle(ctx, key)
	if err != nil {
		return watchEpisodeLayout{}, err
	}
	if show.Adult || show.Type != core.TypeShow {
		return watchEpisodeLayout{}, core.ErrNotFound
	}
	effective, err := c.effectiveEpisodeOrder(ctx, show)
	if err != nil {
		return watchEpisodeLayout{}, err
	}
	layout, _, err := c.readEpisodeLayout(ctx, show, effective.Order)
	entry := watchEpisodeLayout{show: show, layout: layout}
	if err == nil && batch != nil {
		if len(batch) >= 48 {
			clear(batch)
		}
		batch[key] = entry
	}
	return entry, err
}

func (c *Catalog) watchEpisodePlexKeys(ctx context.Context, key core.RatingKey, entry *watchEpisodeLayout) error {
	if entry.plex != nil {
		return nil
	}
	rows, err := c.db.QueryContext(ctx, `SELECT i.provider_id,t.key FROM catalog_titles t`+c.indexedBy("catalog_titles_show")+`
		CROSS JOIN catalog_identity i WHERE t.show_key=? AND t.type='episode'
		AND i.key=t.key AND i.provider=? AND i.kind=?`, entry.show.Key, core.MetadataPlex, core.KindEpisode)
	if err != nil {
		return err
	}
	defer rows.Close()
	ids := map[string]core.RatingKey{}
	for rows.Next() {
		var id string
		var key core.RatingKey
		if err := rows.Scan(&id, &key); err != nil {
			return err
		}
		ids[id] = key
	}
	if err := rows.Err(); err != nil {
		return err
	}
	entry.plex = ids
	if batch, ok := ctx.Value(watchEpisodeBatchKey{}).(map[core.RatingKey]watchEpisodeLayout); ok {
		batch[key] = *entry
	}
	return nil
}

// MatchWatchEpisode joins remote evidence to the show's selected membership.
// Refresh is for an explicit sync job, not an inventory or history read.
func (c *Catalog) MatchWatchEpisode(ctx context.Context, key core.RatingKey, remote WatchEpisode, refresh bool) (core.RatingKey, error) {
	entry, err := c.watchEpisodeLayout(ctx, key)
	if errors.Is(err, core.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	show, order := entry.show, entry.layout.Order
	remote.IDs = episodeIDsOnly(show.IDs, remote.IDs)
	find := func() (core.RatingKey, error) {
		var guidKey core.RatingKey
		if remote.PlexGUID != "" {
			if err := c.watchEpisodePlexKeys(ctx, key, &entry); err != nil {
				return 0, err
			}
			guidKey = entry.plex[remote.PlexGUID]
		}
		var exact, sameNumber, byDateTitle core.RatingKey
		var ambiguousDateTitle bool
		remoteFacts := episodeFacts(core.IDs{}, remote.AirDate, remote.Title)
		for _, ep := range entry.layout.Episodes {
			ids := episodeIDsOnly(show.IDs, ep.IDs)
			if !compatibleEpisodeIDs(ids, remote.IDs) {
				continue
			}
			matchID := remote.IDs.TMDB > 0 && remote.IDs.TMDB == ids.TMDB ||
				remote.IDs.TVDB > 0 && remote.IDs.TVDB == ids.TVDB ||
				remote.IDs.IMDB != "" && remote.IDs.IMDB == ids.IMDB
			if matchID && guidKey != 0 && guidKey != ep.Key {
				return 0, nil
			}
			if matchID || guidKey != 0 && guidKey == ep.Key {
				if exact != 0 && exact != ep.Key {
					return 0, nil
				}
				exact = ep.Key
			}
			if ep.Season == remote.Number.Season && ep.Episode == remote.Number.Episode {
				sameNumber = ep.Key
			}
			if len(remoteFacts) > 0 && !ep.AirDate.IsZero() && ep.AirDate.Format("2006-01-02") == remote.AirDate {
				facts := episodeFacts(core.IDs{}, remote.AirDate, ep.Title)
				if len(facts) > 0 && facts[0] == remoteFacts[0] {
					ambiguousDateTitle = ambiguousDateTitle || byDateTitle != 0 && byDateTitle != ep.Key
					byDateTitle = ep.Key
				}
			}
		}
		if exact != 0 || guidKey != 0 {
			return exact, nil
		}
		if byDateTitle != 0 && !ambiguousDateTitle {
			return byDateTitle, nil
		}
		if len(remoteFacts) > 0 {
			return 0, nil
		}
		if order == remote.Order && remote.IDs == (core.IDs{}) && remote.PlexGUID == "" {
			return sameNumber, nil
		}
		return 0, nil
	}
	match, err := find()
	if err != nil || match != 0 || !refresh {
		return match, err
	}
	ctx = core.WithMetadataRefresh(ctx)
	if order == remote.Order || !providerLayout(show, order) {
		ep, err := c.ResolveEpisodeAt(ctx, show.Key, remote.Number.Season, remote.Number.Episode)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return 0, err
		}
		if !ep.Key.Allocated() && ep.Key != 0 && order == tmdbAired &&
			(remote.IDs.TVDB > 0 && ep.IDs.TVDB == 0 || remote.IDs.IMDB != "" && ep.IDs.IMDB == "") {
			c.MaterializeEpisodeIDs(ctx, ep.Key)
		}
	} else if !watchLayoutComplete(entry.layout) &&
		(remote.IDs != (core.IDs{}) || remote.PlexGUID != "" || remote.Title != "" && remote.AirDate != "") {
		// Different numbering: an observed episode can live in any season.
		// Only the sync retry path may fill this specific show's layout.
		if _, err := c.HydrateEpisodeLayout(ctx, show.Key); err != nil {
			return 0, err
		}
	} else {
		return 0, nil
	}
	if batch, ok := ctx.Value(watchEpisodeBatchKey{}).(map[core.RatingKey]watchEpisodeLayout); ok {
		delete(batch, key)
	}
	entry, err = c.watchEpisodeLayout(ctx, key)
	if err != nil {
		return 0, err
	}
	return find()
}

func watchLayoutComplete(layout EpisodeLayout) bool {
	if len(layout.Seasons) == 0 {
		return false
	}
	for season := range layout.Seasons {
		if !layout.Complete[season] && season > 0 {
			return false
		}
	}
	return true
}

func episodeIDsOnly(show, ids core.IDs) core.IDs {
	if ids.TMDB == show.TMDB {
		ids.TMDB = 0
	}
	if ids.TVDB == show.TVDB {
		ids.TVDB = 0
	}
	if ids.IMDB == show.IMDB {
		ids.IMDB = ""
	}
	return ids
}

// WatchEpisodeTitle returns display coordinates only for an episode that is
// actually in the effective order. Stored coordinates are not a fallback.
func (c *Catalog) WatchEpisodeTitle(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	t, err := c.CachedTitle(ctx, key)
	if err != nil {
		return nil, err
	}
	if t.Type != core.TypeEpisode || t.Adult {
		return nil, core.ErrNotFound
	}
	entry, err := c.watchEpisodeLayout(ctx, t.ShowKey)
	if err != nil {
		return nil, err
	}
	for _, member := range entry.layout.Episodes {
		if member.Key == t.Key {
			t.IDs = episodeIDsOnly(entry.show.IDs, member.IDs)
			t.EpisodeOrder = entry.layout.Order
			applyEpisodeCoordinate(t, member)
			return t, nil
		}
	}
	return nil, core.ErrNotFound
}

// WatchEpisodePlexGUID is the verified episode identity stored by the Plex
// order publisher, independent of the optional Plex frontend GUID worker.
func (c *Catalog) WatchEpisodePlexGUID(ctx context.Context, key core.RatingKey) (string, error) {
	var guid string
	err := c.db.QueryRowContext(ctx, `SELECT provider_id FROM catalog_identity WHERE key=? AND provider=? AND kind=? ORDER BY seq LIMIT 1`,
		key, core.MetadataPlex, core.KindEpisode).Scan(&guid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return guid, err
}
