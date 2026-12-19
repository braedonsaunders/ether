package catalog

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

var (
	ErrWatchIdentityConflict   = errors.New("episode identifiers disagree")
	ErrWatchIdentityAmbiguous  = errors.New("episode evidence identifies several episodes")
	ErrWatchIdentityUnverified = errors.New("published episodes do not verify the observation")
)

// WatchEpisode identifies a remote observation. Its coordinates are not
// evidence when a provider can renumber or replace episodes.
type WatchEpisode struct {
	IDs            core.IDs
	PlexGUID       string
	Title, AirDate string
	Number         core.EpisodeNumber
	Order          core.EpisodeOrder
	VerifiedKey    core.RatingKey
}

type watchEpisodeBatchKey struct{}

type watchEpisodeLayout struct {
	show   *core.Title
	layout EpisodeLayout
	plex   map[string]core.RatingKey
	scope  string
	gen    uint64
}

// WithWatchEpisodeBatch memoizes only the shows referenced by one sequential
// sync batch. The fixed cap also bounds memory during PMS inventory walks.
func WithWatchEpisodeBatch(ctx context.Context) context.Context {
	return context.WithValue(ctx, watchEpisodeBatchKey{}, make(map[core.RatingKey]watchEpisodeLayout))
}

func (c *Catalog) watchEpisodeLayout(ctx context.Context, key core.RatingKey) (watchEpisodeLayout, error) {
	batch, _ := ctx.Value(watchEpisodeBatchKey{}).(map[core.RatingKey]watchEpisodeLayout)
	scope := metadataScope(c.metadataSources.Get(core.MetadataPlex))
	gen := c.writeGen.Load()
	if found, ok := batch[key]; ok && found.scope == scope && found.gen == gen {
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
	entry := watchEpisodeLayout{show: show, layout: layout, scope: scope, gen: gen}
	if err == nil && batch != nil {
		if len(batch) >= 48 {
			clear(batch)
		}
		batch[key] = entry
	}
	return entry, err
}

func (c *Catalog) watchEpisodePlexKeys(ctx context.Context, key core.RatingKey, entry *watchEpisodeLayout) error {
	if entry.plex != nil || entry.scope == "" {
		return nil
	}
	rows, err := c.db.QueryContext(ctx, `SELECT i.provider_id,t.key FROM catalog_titles t`+c.indexedBy("catalog_titles_show")+`
		CROSS JOIN catalog_identity i WHERE t.show_key=? AND t.type='episode'
		AND i.key=t.key AND i.provider=? AND i.kind=? AND i.provider_id LIKE ?`, entry.show.Key, core.MetadataPlex, core.KindEpisode, entry.scope+"/%")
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
		ids[strings.TrimPrefix(id, entry.scope+"/")] = key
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
// It never fetches more data on a miss.
func (c *Catalog) MatchWatchEpisode(ctx context.Context, key core.RatingKey, remote WatchEpisode, _ bool) (core.RatingKey, error) {
	entry, err := c.watchEpisodeLayout(ctx, key)
	if errors.Is(err, core.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if entry.scope != metadataScope(c.metadataSources.Get(core.MetadataPlex)) {
		return 0, nil
	}
	show := entry.show
	remote.IDs = episodeIDsOnly(show.IDs, remote.IDs)
	guidKey := remote.VerifiedKey
	if remote.PlexGUID != "" {
		if err := c.watchEpisodePlexKeys(ctx, key, &entry); err != nil {
			return 0, err
		}
		if published := entry.plex[remote.PlexGUID]; published != 0 {
			if guidKey != 0 && guidKey != published {
				return 0, ErrWatchIdentityConflict
			}
			guidKey = published
		}
	}
	var exact, byDateTitle core.RatingKey
	complete := watchLayoutComplete(entry.layout)
	facts := episodeFacts(core.IDs{}, remote.AirDate, remote.Title)
	ambiguousDateTitle := false
	for _, ep := range entry.layout.Episodes {
		ids := episodeIDsOnly(show.IDs, ep.IDs)
		hasID := sameEpisodeID(ids, remote.IDs)
		if hasID || guidKey == ep.Key {
			if !compatibleEpisodeIDs(ids, remote.IDs) || guidKey != 0 && guidKey != ep.Key {
				return 0, ErrWatchIdentityConflict
			}
			if exact != 0 && exact != ep.Key {
				return 0, ErrWatchIdentityAmbiguous
			}
			exact = ep.Key
		}
		if complete && len(facts) > 0 && !ep.AirDate.IsZero() {
			local := episodeFacts(core.IDs{}, ep.AirDate.Format("2006-01-02"), ep.Title)
			if len(local) > 0 && local[0] == facts[0] {
				if !compatibleEpisodeIDs(ids, remote.IDs) {
					return 0, ErrWatchIdentityConflict
				}
				ambiguousDateTitle = ambiguousDateTitle || byDateTitle != 0
				byDateTitle = ep.Key
			}
		}
	}
	if entry.scope != metadataScope(c.metadataSources.Get(core.MetadataPlex)) {
		return 0, nil
	}
	if exact != 0 {
		return exact, nil
	}
	if guidKey != 0 {
		return 0, ErrWatchIdentityConflict
	}
	if ambiguousDateTitle {
		return 0, ErrWatchIdentityAmbiguous
	}
	if byDateTitle == 0 && complete {
		return 0, ErrWatchIdentityUnverified
	}
	return byDateTitle, nil
}

// HeldEpisodeRange is inventory, not identity matching. The first file
// coordinate must already be tied to the exact active key and named order.
func (c *Catalog) HeldEpisodeRange(ctx context.Context, show, anchor core.RatingKey, order core.EpisodeOrder, season, first int, numbers []int) (map[int]core.RatingKey, error) {
	entry, err := c.watchEpisodeLayout(ctx, show)
	if err != nil {
		return nil, err
	}
	if order.Source == "" || order != entry.layout.Order || entry.scope != metadataScope(c.metadataSources.Get(core.MetadataPlex)) {
		return nil, nil
	}
	start, ok := entry.layout.EpisodeAt(season, first)
	if !ok || start.Key != anchor {
		return nil, nil
	}
	found := make(map[int]core.RatingKey, len(numbers))
	for _, number := range numbers {
		if member, ok := entry.layout.EpisodeAt(season, number); ok {
			found[number] = member.Key
		}
	}
	return found, nil
}

func watchLayoutComplete(layout EpisodeLayout) bool {
	if len(layout.Seasons) == 0 {
		return false
	}
	for season := range layout.Seasons {
		if !layout.Complete[season] {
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
	scope := metadataScope(c.metadataSources.Get(core.MetadataPlex))
	if scope == "" {
		return "", nil
	}
	var guid string
	err := c.db.QueryRowContext(ctx, `SELECT provider_id FROM catalog_identity WHERE key=? AND provider=? AND kind=? AND provider_id LIKE ? ORDER BY seq LIMIT 1`,
		key, core.MetadataPlex, core.KindEpisode, scope+"/%").Scan(&guid)
	if errors.Is(err, sql.ErrNoRows) || scope != metadataScope(c.metadataSources.Get(core.MetadataPlex)) {
		return "", nil
	}
	return strings.TrimPrefix(guid, scope+"/"), err
}
