package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

type orderFetchKey struct {
	show   core.RatingKey
	order  core.EpisodeOrder
	season int // -1 is the manifest
}

// A negative fetched stamp means the provider season changed and its
// replacement must bypass the provider cache. Zero means never fetched.
// orderSeasonDue marks a season whose committed episodes stay published
// while the provider has reported a change: it reads as fetched, is never
// fresh, and is the first season the next refresh replaces.
type orderSeason struct {
	artwork int
	core.SeasonSummary
	key     core.RatingKey
	fetched int64
}

const orderSeasonDue = 1

func (c *Catalog) providerShow(ctx context.Context, show *core.Title, source core.MetadataSource) (core.ProviderRef, error) {
	return c.resolveProviderShow(ctx, show, source, source.ID() != core.MetadataPlex)
}

func (c *Catalog) resolveProviderShow(ctx context.Context, show *core.Title, source core.MetadataSource, publish bool) (core.ProviderRef, error) {
	var id int64
	switch source.ID() {
	case core.MetadataTMDB:
		id = show.IDs.TMDB
	case core.MetadataTVDB:
		id = show.IDs.TVDB
	}
	if id > 0 {
		return core.ProviderRef{Source: source.ID(), ID: strconv.FormatInt(id, 10), Type: core.TypeShow}, nil
	}
	ref := core.ProviderRef{Source: source.ID(), Type: core.TypeShow}
	if source.ID() != core.MetadataPlex {
		var count int
		err := c.db.QueryRowContext(ctx, `SELECT COALESCE(MIN(provider_id),''),COUNT(*) FROM catalog_identity WHERE key=? AND provider=? AND kind=?`,
			show.Key, source.ID(), core.KindShow).Scan(&ref.ID, &count)
		if err != nil {
			return ref, err
		}
		if count > 1 {
			return core.ProviderRef{}, core.ErrMetadataIdentity
		}
		if count == 1 {
			return ref, nil
		}
	}
	refs, err := source.FindByExternal(ctx, show.IDs, core.TypeShow)
	if err != nil {
		return ref, err
	}
	if len(refs) != 1 || refs[0].ID == "" || refs[0].Source != source.ID() || refs[0].Type != core.TypeShow {
		return ref, core.ErrNotFound
	}
	candidate, err := source.Lookup(ctx, refs[0])
	if err != nil {
		return ref, err
	}
	if candidate == nil || candidate.Type != core.TypeShow {
		return ref, core.ErrNotFound
	}
	ids, err := sourceReferenceIDs(refs[0], candidate.IDs)
	if err != nil || !matchIdentity(show.IDs, ids).compatible() ||
		!(show.IDs.TMDB > 0 && show.IDs.TMDB == ids.TMDB ||
			show.IDs.TVDB > 0 && show.IDs.TVDB == ids.TVDB ||
			show.IDs.IMDB != "" && show.IDs.IMDB == ids.IMDB) {
		return ref, core.ErrMetadataIdentity
	}
	if !publish || source.ID() == core.MetadataPlex {
		return refs[0], nil
	}

	tx, err := store.WorkDB(ctx, c.db).BeginTx(ctx, nil)
	if err != nil {
		return ref, err
	}
	defer tx.Rollback()
	if _, _, err := lockTitleRow(ctx, tx, show.Key, store.DialectOf(c.db) == store.Postgres); err != nil {
		return ref, err
	}
	_, match, err := titleIdentityAt(ctx, tx, show.Key, core.TypeShow, ids)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ref, err
	}
	if !match.compatible() {
		return ref, core.ErrMetadataIdentity
	}
	key, err := putSourceIdentity(ctx, tx, core.KindShow, source.ID(), refs[0].ID, show.Key, c.now().Unix())
	if err != nil {
		return ref, err
	}
	if key != show.Key {
		return ref, core.ErrNotFound
	}
	return refs[0], tx.Commit()
}

func (c *Catalog) orderManifest(ctx context.Context, show core.RatingKey, order core.EpisodeOrder) ([]orderSeason, int64, error) {
	if order.Source == core.MetadataPlex {
		if orderAccountScope(ctx) == "" {
			ctx = c.bindOrderAccount(ctx, c.metadataSources.Get(order.Source))
		}
		if c.checkOrderAccount(ctx, order.Source) != nil {
			return nil, 0, nil
		}
	}
	rows, stamp, err := readOrderManifest(ctx, c.metadataReader(ctx), show, order)
	if c.checkOrderAccount(ctx, order.Source) != nil {
		return nil, 0, nil
	}
	return rows, stamp, err
}

func readOrderManifest(ctx context.Context, db identityQueryDB, show core.RatingKey, order core.EpisodeOrder) ([]orderSeason, int64, error) {
	var fetched int64
	err := store.ScanRead(ctx, db, `SELECT fetched_at FROM catalog_order_manifest
 WHERE show_key=? AND provider=? AND order_kind=? AND account_scope=?`, []any{show, order.Source, order.Kind, orderAccountScope(ctx)}, &fetched)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	rows, err := store.QueryRead(ctx, db, `SELECT s.season,s.season_key,s.title,s.summary,s.poster,s.air_date,s.episode_count,s.fetched_at,s.provider_id,COALESCE(t.manual_artwork,0)
 FROM catalog_order_seasons s LEFT JOIN catalog_titles t ON t.key=s.season_key
 JOIN catalog_order_manifest m ON m.show_key=s.show_key AND m.provider=s.provider AND m.order_kind=s.order_kind
 WHERE s.show_key=? AND s.provider=? AND s.order_kind=? AND m.account_scope=? ORDER BY s.season`, show, order.Source, order.Kind, orderAccountScope(ctx))
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	seasons := []orderSeason{}
	for rows.Next() {
		var row orderSeason
		if err := rows.Scan(&row.Season, &row.key, &row.Title, &row.Summary, &row.PosterPath, &row.AirDate, &row.EpisodeCount, &row.fetched, &row.Ref.ID, &row.artwork); err != nil {
			return nil, 0, err
		}
		row.Ref.Source, row.Ref.Type = order.Source, core.TypeSeason
		seasons = append(seasons, row)
	}
	return seasons, fetched, rows.Err()
}

func (c *Catalog) orderFresh(fetched int64) bool {
	return fetched > 0 && c.now().Sub(time.Unix(fetched, 0)) < c.staleAfter
}

// WithPublishedMetadata keeps client metadata reads on committed catalogue data.
func WithPublishedMetadata(ctx context.Context) context.Context {
	return core.WithPublishedMetadata(ctx)
}

func publishedMetadata(ctx context.Context) bool {
	return core.PublishedMetadata(ctx)
}

func (c *Catalog) ensureOrderManifest(ctx context.Context, show *core.Title, order core.EpisodeOrder) ([]orderSeason, error) {
	source := c.metadataSources.Get(order.Source)
	if order.Source != core.MetadataManual && (source == nil || !source.Configured()) {
		return nil, nil
	}
	seasons, stamp, err := c.orderManifest(ctx, show.Key, order)
	if err != nil || source == nil || !source.Configured() || publishedMetadata(ctx) ||
		!core.MetadataRefreshRequested(ctx) && (!scheduleRefresh(ctx) || c.orderFresh(stamp)) {
		if err == nil && stamp == 0 {
			core.ReportDetailPending(ctx, show.Key, "seasons")
		}
		return seasons, err
	}
	if err := c.refreshOrderManifest(ctx, show, order, source); err != nil {
		return nil, err
	}
	seasons, _, err = c.orderManifest(ctx, show.Key, order)
	return seasons, err
}

func (c *Catalog) refreshOrderManifest(ctx context.Context, show *core.Title, order core.EpisodeOrder, source core.MetadataSource) error {
	ctx = c.bindOrderAccount(ctx, source)
	publish := func(ctx context.Context) (struct{}, error) {
		_, current, err := readOrderManifest(ctx, c.db, show.Key, order)
		if err != nil || c.orderFresh(current) && !core.MetadataRefreshRequested(ctx) {
			return struct{}{}, err
		}
		ref, provided := ctx.Value(publishedShowRefKey{}).(core.ProviderRef)
		if !provided || ref.Source != source.ID() {
			ref, err = c.resolveProviderShow(ctx, show, source, false)
			if err != nil {
				return struct{}{}, err
			}
		}
		rows, err := source.Seasons(ctx, ref, order)
		if err != nil {
			return struct{}{}, err
		}
		return struct{}{}, c.storeOrderManifest(context.WithValue(ctx, publishedShowRefKey{}, ref), show, order, rows)
	}
	if ctx.Value(orderJobKey{}) != nil {
		// A foreground manifest write can't advance the leased cursor.
		// Only the job's own publication may report this step complete.
		_, err := publish(ctx)
		return err
	}
	_, err := c.orderFlights.Do(ctx, orderFetchKey{show.Key, order, -1}, publish)
	return err
}

func (c *Catalog) beginOrderWrite(ctx context.Context, show core.RatingKey) (*sql.Tx, error) {
	tx, err := store.WorkDB(ctx, c.db).BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	// SQLite starts an immediate transaction. PostgreSQL takes the same
	// parent lock as canonical writes before changing the order projections.
	if store.DialectOf(c.db) == store.Postgres {
		var locked int64
		locked, err = store.LockCatalogueShows(ctx, tx, []int64{int64(show)}, nil)
		if err == nil && locked == 0 {
			err = core.ErrNotFound
		}
	} else {
		var key core.RatingKey
		err = tx.QueryRowContext(ctx, `SELECT key FROM catalog_titles WHERE key=? AND type='show'`, show).Scan(&key)
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = core.ErrNotFound
	}
	if err == nil {
		err = c.fenceOrderJob(ctx, tx)
	}

	if err != nil {
		tx.Rollback()
		return nil, err
	}
	return tx, nil
}

func (c *Catalog) storeOrderManifest(ctx context.Context, show *core.Title, order core.EpisodeOrder, rows []core.SeasonSummary) error {
	release, err := c.acquireOrderPublication(ctx, order.Source)
	if err != nil {
		return err
	}
	defer release()
	tx, err := c.beginOrderWrite(ctx, show.Key)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := c.checkOrderAccount(ctx, order.Source); err != nil {
		return err
	}
	withdrawn, err := writeOrderManifest(ctx, tx, show, order, rows, c.now().Unix(), store.DialectOf(c.db) == store.Postgres)
	if err != nil {
		return err
	}
	if withdrawn {
		if err := c.republishReleaseCrosswalk(ctx, tx, show, order); err != nil {
			return err
		}
	}
	if err := c.finishOrderPublication(ctx, tx, show.Key, order); err != nil {
		return err
	}
	c.hasEpisodeLayouts.Store(true)
	return nil
}

// A forced tree refresh publishes the manifest and all validated memberships
// together, so incomplete provider reads leave the last complete order intact.
func (c *Catalog) storeOrderTree(ctx context.Context, show *core.Title, order core.EpisodeOrder, summaries []core.SeasonSummary, episodes map[int][]core.EpisodeDetail) error {
	release, err := c.acquireOrderPublication(ctx, order.Source)
	if err != nil {
		return err
	}
	defer release()
	tx, err := c.beginOrderWrite(ctx, show.Key)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := c.checkOrderAccount(ctx, order.Source); err != nil {
		return err
	}
	withdrawn, err := writeOrderManifest(ctx, tx, show, order, summaries, c.now().Unix(), store.DialectOf(c.db) == store.Postgres)
	if err != nil {
		return err
	}
	if withdrawn {
		if err := c.republishReleaseCrosswalk(ctx, tx, show, order); err != nil {
			return err
		}
	}
	seasons, _, err := readOrderManifest(ctx, tx, show.Key, order)
	if err != nil {
		return err
	}
	batch := make([]orderSeasonEpisodes, 0, len(seasons))
	for _, season := range seasons {
		batch = append(batch, orderSeasonEpisodes{season, episodes[season.Season]})
	}
	if err := c.writeOrderSeasons(ctx, tx, show, order, batch); err != nil {
		return err
	}
	if err := c.finishOrderPublication(ctx, tx, show.Key, order); err != nil {
		return err
	}
	c.hasEpisodeLayouts.Store(true)
	return nil
}

// writeOrderManifest publishes season headers. It reports whether it withdrew
// committed episodes (a removed or replaced provider season), which is the
// only way a header write can change the show's membership. A header that
// merely differs leaves the season's episodes and their stamp in place: the
// last complete publication stays readable until its replacement commits.
func writeOrderManifest(ctx context.Context, tx *sql.Tx, show *core.Title, order core.EpisodeOrder, rows []core.SeasonSummary, now int64, postgres bool) (withdrawn bool, err error) {
	if order.Source == core.MetadataPlex {
		for _, table := range []string{"catalog_order_episodes", "catalog_order_seasons"} {
			result, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE show_key=? AND provider=? AND order_kind=?
 AND NOT EXISTS (SELECT 1 FROM catalog_order_manifest m WHERE m.show_key=? AND m.provider=? AND m.order_kind=? AND m.account_scope=?)`,
				show.Key, order.Source, order.Kind, show.Key, order.Source, order.Kind, orderAccountScope(ctx))
			if err != nil {
				return false, err
			}
			if n, _ := result.RowsAffected(); n != 0 {
				withdrawn = true
			}
		}
	}
	seen := map[int]bool{}
	for _, row := range rows {
		if row.Season < 0 || seen[row.Season] {
			return false, fmt.Errorf("catalog: duplicate or invalid season in order")
		}
		seen[row.Season] = true
		var key core.RatingKey
		var previousID string
		var previousCount int
		var previousTitle, previousSummary, previousPoster, previousDate string
		err := tx.QueryRowContext(ctx, `SELECT season_key,provider_id,episode_count,title,summary,poster,air_date FROM catalog_order_seasons WHERE show_key=? AND provider=? AND order_kind=? AND season=?`, show.Key, order.Source, order.Kind, row.Season).
			Scan(&key, &previousID, &previousCount, &previousTitle, &previousSummary, &previousPoster, &previousDate)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		// Header identity and count alone don't prove the leaves still match:
		// an authoritative refresh can move episodes without changing either.
		// Such a season is due for a new read, not unpublished.
		due := core.MetadataRefreshRequested(ctx) || previousID != row.Ref.ID ||
			(row.EpisodeCount >= 0 && row.EpisodeCount != previousCount) ||
			previousTitle != row.Title || previousSummary != row.Summary || previousPoster != row.PosterPath ||
			(row.AirDate != "" && previousDate != row.AirDate)
		if key != 0 && previousID != row.Ref.ID {
			withdrawn = true
			if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_order_episodes WHERE show_key=? AND provider=? AND order_kind=? AND season=?`,
				show.Key, order.Source, order.Kind, row.Season); err != nil {
				return false, err
			}
			if order.Source == core.MetadataTVDB {
				// These values are observations from the season-number cache.
				row.AirDate, row.EpisodeCount = "", 0
			}
		}
		if key == 0 {
			if order == tmdbAired && row.Season < 1000 && show.IDs.TMDB > 0 && !show.Key.Allocated() {
				key = core.SeasonKey(show.IDs.TMDB, row.Season)
			} else {
				id := fmt.Sprintf("%s:%s:%d", show.Key, order.Kind, row.Season)
				if row.Ref.ID != "" {
					id = fmt.Sprintf("%s:%s:%s", show.Key, order.Kind, row.Ref.ID)
				}
				key, err = putSourceIdentity(ctx, tx, core.KindSeason, order.Source, scopedProviderID(ctx, order.Source, id), 0, now)
				if err != nil {
					return false, err
				}
			}
		}
		t := orderedSeasonTitle(show, order, orderSeason{SeasonSummary: row, key: key})
		if order.Source == core.MetadataPlex {
			t.Title, t.SeasonTitle, t.Summary, t.PosterPath, t.Released, t.ChildCount, t.LeafCount = "", "", "", "", time.Time{}, 0, 0
		}
		var exists int
		err = tx.QueryRowContext(ctx, `SELECT 1 FROM catalog_titles WHERE key=?`, key).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			if err = upsertOne(ctx, tx, t, upsertOpts{detail: true, postgres: postgres}, now); err != nil {
				return false, err
			}
		} else if err != nil {
			return false, err
		}
		if key.Allocated() {
			if err := saveAllocatedAncestry(ctx, tx, key, show.Key, show.Key, row.Season, 0); err != nil {
				return false, err
			}
		}
		// A replaced provider season has lost its episodes (-1). A season
		// never fetched stays so. One with committed episodes keeps them and
		// is at most marked due.
		_, err = tx.ExecContext(ctx, `INSERT INTO catalog_order_seasons(show_key,provider,order_kind,season,season_key,title,summary,poster,air_date,episode_count,provider_id)
 VALUES (?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(show_key,provider,order_kind,season) DO UPDATE SET
 season_key=excluded.season_key,title=excluded.title,summary=excluded.summary,poster=excluded.poster,
 air_date=CASE WHEN excluded.provider_id<>catalog_order_seasons.provider_id OR (catalog_order_seasons.fetched_at<>-1 AND excluded.air_date<>'') THEN excluded.air_date ELSE catalog_order_seasons.air_date END,
 fetched_at=CASE WHEN excluded.provider_id<>catalog_order_seasons.provider_id THEN -1 WHEN catalog_order_seasons.fetched_at<=0 THEN catalog_order_seasons.fetched_at WHEN ?=1 THEN `+strconv.Itoa(orderSeasonDue)+` ELSE catalog_order_seasons.fetched_at END,
 episode_count=CASE WHEN excluded.provider_id<>catalog_order_seasons.provider_id OR (catalog_order_seasons.fetched_at<>-1 AND excluded.episode_count>=0) THEN excluded.episode_count ELSE catalog_order_seasons.episode_count END,provider_id=excluded.provider_id`,
			show.Key, order.Source, order.Kind, row.Season, key, row.Title, row.Summary, row.PosterPath, row.AirDate, row.EpisodeCount, row.Ref.ID, due)
		if err != nil {
			return false, err
		}
	}
	existing, err := tx.QueryContext(ctx, `SELECT season FROM catalog_order_seasons WHERE show_key=? AND provider=? AND order_kind=?`, show.Key, order.Source, order.Kind)
	if err != nil {
		return false, err
	}
	var removed []int
	for existing.Next() {
		var n int
		if err := existing.Scan(&n); err != nil {
			existing.Close()
			return false, err
		}
		if !seen[n] {
			removed = append(removed, n)
		}
	}
	err = existing.Err()
	existing.Close()
	if err != nil {
		return false, err
	}
	for _, n := range removed {
		withdrawn = true
		for _, table := range []string{"catalog_order_seasons", "catalog_order_episodes"} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE show_key=? AND provider=? AND order_kind=? AND season=?`, show.Key, order.Source, order.Kind, n); err != nil {
				return false, err
			}
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO catalog_order_manifest(show_key,provider,order_kind,fetched_at,account_scope) VALUES (?,?,?,?,?)
 ON CONFLICT(show_key,provider,order_kind) DO UPDATE SET fetched_at=excluded.fetched_at,account_scope=excluded.account_scope`, show.Key, order.Source, order.Kind, now, orderAccountScope(ctx))
	return withdrawn, err
}

func (c *Catalog) commitOrderWrite(tx *sql.Tx) error {
	if err := tx.Commit(); err != nil {
		return err
	}
	c.writeGen.Add(1)
	return nil
}

func (c *Catalog) ensureOrderSeason(ctx context.Context, show *core.Title, order core.EpisodeOrder, season orderSeason) error {
	if publishedMetadata(ctx) || !core.MetadataRefreshRequested(ctx) && (!scheduleRefresh(ctx) || c.orderFresh(season.fetched)) {
		if season.fetched <= 0 {
			core.ReportPendingEpisodeList(ctx, season.key)
		}
		return nil
	}
	source := c.metadataSources.Get(order.Source)
	if source == nil || !source.Configured() {
		return nil
	}
	ctx = c.bindOrderAccount(ctx, source)
	ownedShow := cloneTitle(*show)
	load := func(ctx context.Context) error {
		show := &ownedShow
		_, err := c.orderFlights.Do(ctx, orderFetchKey{show.Key, order, season.Season}, func(ctx context.Context) (struct{}, error) {
			if err := c.db.QueryRowContext(ctx, `SELECT s.season_key,s.provider_id,s.fetched_at FROM catalog_order_seasons s
 JOIN catalog_order_manifest m USING(show_key,provider,order_kind)
 WHERE s.show_key=? AND s.provider=? AND s.order_kind=? AND s.season=? AND m.account_scope=?`,
				show.Key, order.Source, order.Kind, season.Season, orderAccountScope(ctx)).
				Scan(&season.key, &season.Ref.ID, &season.fetched); err != nil {
				return struct{}{}, err
			}
			if c.orderFresh(season.fetched) && !core.MetadataRefreshRequested(ctx) {
				return struct{}{}, nil
			}
			ref, err := c.resolveProviderShow(ctx, show, source, false)
			if err != nil {
				return struct{}{}, err
			}
			return struct{}{}, c.refreshOrderSeason(context.WithValue(ctx, publishedShowRefKey{}, ref), show, order, season, source, ref)
		})
		return err
	}
	return load(ctx)
}

type orderSeasonEpisodes struct {
	season orderSeason
	rows   []core.EpisodeDetail
}

type orderMoves struct{ seasons map[int]bool }

func (*orderMoves) Error() string { return "Provider episodes changed seasons" }

func (c *Catalog) refreshOrderSeason(ctx context.Context, show *core.Title, order core.EpisodeOrder, season orderSeason, source core.MetadataSource, ref core.ProviderRef) error {
	fetchCtx := ctx
	if season.fetched < 0 {
		fetchCtx = core.WithMetadataRefresh(ctx)
	}
	rows, err := core.MetadataSeasonEpisodes(fetchCtx, source, ref, order, season.SeasonSummary)
	if err != nil {
		return err
	}
	batch := []orderSeasonEpisodes{{season, rows}}
	err = c.storeOrderSeason(ctx, show, order, season, rows)
	var moves *orderMoves
	for errors.As(err, &moves) {
		// Re-read the requested season too, so all sides of a move come
		// from a fresh provider read (the usual request may use its cache).
		if len(batch) == 1 {
			fetchCtx = core.WithMetadataRefresh(ctx)
			batch[0].rows, err = core.MetadataSeasonEpisodes(fetchCtx, source, ref, order, season.SeasonSummary)
			if err != nil {
				return err
			}
		}
		seasons, _, readErr := c.orderManifest(ctx, show.Key, order)
		if readErr != nil {
			return readErr
		}
		for _, current := range seasons {
			if !moves.seasons[current.Season] {
				continue
			}
			rows, err := core.MetadataSeasonEpisodes(fetchCtx, source, ref, order, current.SeasonSummary)
			if err != nil {
				return err
			}
			batch = append(batch, orderSeasonEpisodes{current, rows})
			delete(moves.seasons, current.Season)
		}
		if len(moves.seasons) != 0 {
			return core.ErrNotFound
		}
		err = c.storeOrderSeasons(ctx, show, order, batch)
	}
	return err
}

type matchEpisode struct {
	key        core.RatingKey
	ids        core.IDs
	storedIDs  core.IDs
	number     core.EpisodeNumber
	name, date string
}

func (c *Catalog) storeOrderSeason(ctx context.Context, show *core.Title, order core.EpisodeOrder, season orderSeason, rows []core.EpisodeDetail) error {
	return c.storeOrderSeasons(ctx, show, order, []orderSeasonEpisodes{{season, rows}})
}

func (c *Catalog) storeOrderSeasons(ctx context.Context, show *core.Title, order core.EpisodeOrder, batch []orderSeasonEpisodes) error {
	release, err := c.acquireOrderPublication(ctx, order.Source)
	if err != nil {
		return err
	}
	defer release()
	tx, err := c.beginOrderWrite(ctx, show.Key)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := c.checkOrderAccount(ctx, order.Source); err != nil {
		return err
	}
	if err := c.writeOrderSeasons(ctx, tx, show, order, batch); err != nil {
		return err
	}
	return c.finishOrderPublication(ctx, tx, show.Key, order)
}

func (c *Catalog) writeOrderSeasons(ctx context.Context, tx *sql.Tx, show *core.Title, order core.EpisodeOrder, batch []orderSeasonEpisodes) error {
	seasons := make(map[int]orderSeason, len(batch))
	firstAir := make(map[int]string, len(batch))
	refs := map[string]bool{}
	var rows []core.EpisodeDetail
	for _, item := range batch {
		season := item.season
		if _, exists := seasons[season.Season]; exists {
			return core.ErrNotAvailable
		}
		var key core.RatingKey
		var providerID string
		err := tx.QueryRowContext(ctx, `SELECT season_key,provider_id FROM catalog_order_seasons
 WHERE show_key=? AND provider=? AND order_kind=? AND season=?`, show.Key, order.Source, order.Kind, season.Season).Scan(&key, &providerID)
		if err != nil {
			return err
		}
		if key != season.key || providerID != season.Ref.ID {
			return core.ErrNotAvailable
		}
		seasons[season.Season] = season
		seen := map[int]bool{}
		for _, row := range item.rows {
			if row.Season != season.Season || row.Episode < 0 || seen[row.Episode] || refs[row.Ref.ID] || row.Ref.ID == "" || row.Ref.Source != order.Source {
				return fmt.Errorf("catalog: invalid or duplicate provider episode")
			}
			seen[row.Episode], refs[row.Ref.ID] = true, true
			row.IDs = episodeIDsOnly(show.IDs, row.IDs)
			if date := firstAir[season.Season]; !metadataDate(row.AirDate).IsZero() && (date == "" || row.AirDate < date) {
				firstAir[season.Season] = row.AirDate
			}
			rows = append(rows, row)
		}
	}
	existing, err := tx.QueryContext(ctx, `SELECT key,tmdb_id,tvdb,imdb,season,episode,title,released_ts FROM catalog_titles WHERE show_key=? AND type='episode'`, show.Key)
	if err != nil {
		return err
	}
	var episodes []matchEpisode
	for existing.Next() {
		var row matchEpisode
		var released int64
		if err := existing.Scan(&row.key, &row.ids.TMDB, &row.ids.TVDB, &row.ids.IMDB, &row.number.Season, &row.number.Episode, &row.name, &released); err != nil {
			existing.Close()
			return err
		}
		row.storedIDs, row.ids = row.ids, episodeIDsOnly(show.IDs, row.ids)
		if released != 0 {
			row.date = time.Unix(released, 0).UTC().Format(time.DateOnly)
		}
		episodes = append(episodes, row)
	}
	err = existing.Err()
	existing.Close()
	if err != nil {
		return err
	}
	// Lock in exact identities before considering any heuristic match.
	assigned := make([]core.RatingKey, len(rows))
	providerKeys := make([]core.RatingKey, len(rows))
	used := map[core.RatingKey]bool{}
	occupied := map[core.RatingKey]int{}
	taken, err := tx.QueryContext(ctx, `SELECT episode_key,season FROM catalog_order_episodes WHERE show_key=? AND provider=? AND order_kind=?`, show.Key, order.Source, order.Kind)
	if err != nil {
		return err
	}
	for taken.Next() {
		var key core.RatingKey
		var number int
		if err := taken.Scan(&key, &number); err != nil {
			taken.Close()
			return err
		}
		if _, replacing := seasons[number]; !replacing {
			occupied[key], used[key] = number, true
		}
	}
	err = taken.Err()
	taken.Close()
	if err != nil {
		return err
	}
	episodeByKey := make(map[core.RatingKey]matchEpisode, len(episodes))
	facts := map[episodeMatchFact][]core.RatingKey{}
	for _, ep := range episodes {
		episodeByKey[ep.key] = ep
		for _, item := range episodeFacts(ep.ids, "", "") {
			facts[item] = append(facts[item], ep.key)
		}
	}
	moves := &orderMoves{seasons: map[int]bool{}}
	for i, row := range rows {
		key, err := sourceIdentity(ctx, tx, core.KindEpisode, order.Source, scopedProviderID(ctx, order.Source, row.Ref.ID))
		if err == nil {
			previous, found := episodeByKey[key]
			if !found || !compatibleEpisodeIDs(previous.ids, row.IDs) {
				return core.ErrMetadataIdentity
			}
			if number, exists := occupied[key]; exists {
				moves.seasons[number] = true
				continue
			}
			if used[key] {
				return fmt.Errorf("catalog: episode repeated across provider season coordinates")
			}
			assigned[i], used[key] = key, true
			providerKeys[i] = key
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if len(moves.seasons) != 0 {
		return moves
	}
	proposed := make([]core.RatingKey, len(rows))
	proposalCount := map[core.RatingKey]int{}
	for i, row := range rows {
		candidate, disputed := assigned[i], false
		for _, item := range episodeFacts(row.IDs, "", "") {
			for _, key := range facts[item] {
				if candidate != 0 && candidate != key || !compatibleEpisodeIDs(episodeByKey[key].ids, row.IDs) {
					disputed = true
				} else {
					candidate = key
				}
			}
		}
		if disputed && providerKeys[i] != 0 {
			return core.ErrMetadataIdentity
		}
		if !disputed && candidate != 0 && !used[candidate] {
			proposed[i] = candidate
			proposalCount[candidate]++
		}
	}
	for i, key := range proposed {
		if key != 0 && proposalCount[key] == 1 {
			assigned[i], used[key] = key, true
		}
	}
	now := c.now().Unix()
	keys := make([]core.RatingKey, len(rows))
	mapped := make(map[core.RatingKey]bool, len(rows))
	for i, row := range rows {
		preferred := assigned[i]
		key := providerKeys[i]
		if key == 0 {
			key, err = putSourceIdentity(ctx, tx, core.KindEpisode, order.Source, scopedProviderID(ctx, order.Source, row.Ref.ID), preferred, now)
			if err != nil {
				return err
			}
		}
		if _, exists := occupied[key]; exists || mapped[key] {
			return fmt.Errorf("catalog: episode repeated across provider season coordinates")
		}
		keys[i], mapped[key] = key, true
	}
	// The show's release translation is derived from these rows. It is
	// rebuilt only when what it reads actually changes.
	type leaf struct {
		key        core.RatingKey
		absolute   int
		air, title string
	}
	published := map[core.EpisodeNumber]leaf{}
	changed := false
	for _, item := range batch {
		changed = changed || item.season.fetched <= 0
		old, err := tx.QueryContext(ctx, `SELECT episode,episode_key,absolute,air_date,title FROM catalog_order_episodes
 WHERE show_key=? AND provider=? AND order_kind=? AND season=?`, show.Key, order.Source, order.Kind, item.season.Season)
		if err != nil {
			return err
		}
		for old.Next() {
			number, row := core.EpisodeNumber{Season: item.season.Season}, leaf{}
			if err := old.Scan(&number.Episode, &row.key, &row.absolute, &row.air, &row.title); err != nil {
				old.Close()
				return err
			}
			published[number] = row
		}
		err = old.Err()
		old.Close()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_order_episodes WHERE show_key=? AND provider=? AND order_kind=? AND season=?`, show.Key, order.Source, order.Kind, item.season.Season); err != nil {
			return err
		}
	}
	changed = changed || len(published) != len(rows)
	for i, row := range rows {
		season, key := seasons[row.Season], keys[i]
		changed = changed || published[core.EpisodeNumber{Season: row.Season, Episode: row.Episode}] != leaf{key, row.Absolute, row.AirDate, row.Title}
		if previous, ok := episodeByKey[key]; ok {
			ids := mergeSourceIDs(previous.ids, row.IDs)
			if ids != previous.storedIDs {
				changed = true
				_, err = tx.ExecContext(ctx, `UPDATE catalog_titles SET tmdb_id=?,tvdb=?,imdb=? WHERE key=?`, ids.TMDB, ids.TVDB, ids.IMDB, key)
				if err != nil {
					return err
				}
			}
		} else {
			changed = true
			sn, en := row.Season, row.Episode
			if row.Aired != nil {
				sn, en = row.Aired.Season, row.Aired.Episode
			}
			t := core.Title{Key: key, Type: core.TypeEpisode, IDs: row.IDs, ShowKey: show.Key, ShowIDs: show.IDs, ShowTitle: show.Title, ShowEpisodeCount: show.LeafCount, SeasonTitle: season.Title,
				Season: sn, Episode: en, Title: row.Title, Summary: row.Summary, StillPath: row.StillPath, Released: metadataDate(row.AirDate), Runtime: time.Duration(row.RuntimeMinutes) * time.Minute}
			if order.Source == core.MetadataPlex {
				t.Title, t.SeasonTitle, t.Summary, t.StillPath, t.Released, t.Runtime = "", "", "", "", time.Time{}, 0
			}
			if err := upsertOne(ctx, tx, t, upsertOpts{detail: true, postgres: store.DialectOf(c.db) == store.Postgres}, now); err != nil {
				return err
			}
		}
		if key.Allocated() {
			sn, en := row.Season, row.Episode
			if row.Aired != nil {
				sn, en = row.Aired.Season, row.Aired.Episode
			}
			if err := saveAllocatedAncestry(ctx, tx, key, show.Key, season.key, sn, en); err != nil {
				return err
			}
		}

		if err := insertOrderEpisode(ctx, tx, show.Key, order, key, row); err != nil {
			return err
		}
	}
	for _, item := range batch {
		n := item.season.Season
		if _, err := tx.ExecContext(ctx, `UPDATE catalog_order_seasons SET fetched_at=?,episode_count=?,air_date=?
 WHERE show_key=? AND provider=? AND order_kind=? AND season=?`, now, len(item.rows), firstAir[n], show.Key, order.Source, order.Kind, n); err != nil {
			return err
		}
	}
	if !changed {
		return nil
	}
	return c.republishReleaseCrosswalk(ctx, tx, show, order)
}

func insertOrderEpisode(ctx context.Context, tx *sql.Tx, show core.RatingKey, order core.EpisodeOrder, key core.RatingKey, row core.EpisodeDetail) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO catalog_order_episodes(show_key,provider,order_kind,season,episode,episode_key,absolute,air_date,title,summary,still,runtime_min,provider_id) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		show, order.Source, order.Kind, row.Season, row.Episode, key, row.Absolute, row.AirDate, row.Title, row.Summary, row.StillPath, row.RuntimeMinutes, row.Ref.ID)
	return err
}

type episodeMatchFact struct {
	kind  int
	value string
}

func episodeFacts(ids core.IDs, date, name string) []episodeMatchFact {
	var facts []episodeMatchFact
	if ids.TMDB > 0 {
		facts = append(facts, episodeMatchFact{1, strconv.FormatInt(ids.TMDB, 10)})
	}
	if ids.TVDB > 0 {
		facts = append(facts, episodeMatchFact{2, strconv.FormatInt(ids.TVDB, 10)})
	}
	if ids.IMDB != "" {
		facts = append(facts, episodeMatchFact{3, ids.IMDB})
	}
	if normalized := releaseparse.NormalizeTitle(name); date != "" && normalized != "" {
		facts = append(facts, episodeMatchFact{4, date + " " + normalized})
	}
	return facts
}

func compatibleEpisodeIDs(a, b core.IDs) bool {
	return (a.TMDB == 0 || b.TMDB == 0 || a.TMDB == b.TMDB) &&
		(a.TVDB == 0 || b.TVDB == 0 || a.TVDB == b.TVDB) &&
		(a.IMDB == "" || b.IMDB == "" || a.IMDB == b.IMDB)
}

func sameEpisodeID(a, b core.IDs) bool {
	return a.TMDB > 0 && a.TMDB == b.TMDB || a.TVDB > 0 && a.TVDB == b.TVDB || a.IMDB != "" && a.IMDB == b.IMDB
}

func orderedSeasonTitle(show *core.Title, order core.EpisodeOrder, row orderSeason) core.Title {
	date := metadataDate(row.AirDate)
	t := core.Title{Key: row.key, Type: core.TypeSeason, ShowKey: show.Key, ShowIDs: show.IDs, ShowTitle: show.Title, ParentKey: show.Key,
		ManualArtwork: row.artwork, Season: row.Season, Title: row.Title, SeasonTitle: row.Title, Summary: row.Summary, PosterPath: row.PosterPath, Released: date, ChildCount: max(row.EpisodeCount, 0), LeafCount: max(row.EpisodeCount, 0), EpisodeOrder: order}
	if row.fetched <= 0 {
		t.SeasonSummaryOnly = true
		t.SeasonSummaryEpisodeCount = t.ChildCount
	}
	id, _ := strconv.ParseInt(row.Ref.ID, 10, 64)
	switch order.Source {
	case core.MetadataTMDB:
		t.IDs.TMDB = id
	case core.MetadataTVDB:
		t.IDs.TVDB = id
	}

	if !date.IsZero() {
		t.Year = date.Year()
	}
	t.ContentRating, t.ContentRatingSource, t.Rating = show.ContentRating, show.ContentRatingSource, show.Rating
	t.Adult, t.ContentRatings, t.EnforcementRating = show.Adult, show.ContentRatings, show.EnforcementRating
	t.ShowYear, t.ShowOriginalTitle, t.BackdropPath = show.Year, show.OriginalTitle, show.BackdropPath
	t.Genres, t.Studios, t.Countries = show.Genres, show.Studios, show.Countries
	return t
}

func orderedSeason(seasons []orderSeason, n int) (orderSeason, bool) {
	i := sort.Search(len(seasons), func(i int) bool { return seasons[i].Season >= n })
	if i < len(seasons) && seasons[i].Season == n {
		return seasons[i], true
	}
	return orderSeason{}, false
}

// The first established ancestry remains available after coordinate changes.
// Effective numbering is read separately from the selected layout.
func saveAllocatedAncestry(ctx context.Context, tx *sql.Tx, key, show, parent core.RatingKey, season, episode int) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO catalog_allocated_child(key,show_key,parent_key,kind,season,episode)
 VALUES (?,?,?,?,?,?) ON CONFLICT(key) DO NOTHING`, key, show, parent, key.Kind(), season, episode)
	return err
}
