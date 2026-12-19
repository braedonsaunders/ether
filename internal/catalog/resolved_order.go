package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("catalog", 111, `
ALTER TABLE catalog_order_manifest ADD COLUMN account_scope TEXT NOT NULL DEFAULT '';
ALTER TABLE catalog_release_crosswalk ADD COLUMN account_scope TEXT NOT NULL DEFAULT '';
CREATE TABLE catalog_resolved_order (
 show_key BIGINT PRIMARY KEY,
 provider TEXT NOT NULL,
 order_kind TEXT NOT NULL,
 account_scope TEXT NOT NULL
);
INSERT INTO catalog_resolved_order(show_key,provider,order_kind,account_scope)
 SELECT o.show_key,o.provider,o.order_kind,'' FROM catalog_episode_order o JOIN catalog_order_manifest m
 ON m.show_key=o.show_key AND m.provider=o.provider AND m.order_kind=o.order_kind
 WHERE o.provider<>'plex';
`)
	store.Register("catalog", 112, `
CREATE TABLE catalog_plex_show_snapshot (
 show_key BIGINT NOT NULL,
 account_scope TEXT NOT NULL,
 title TEXT NOT NULL,
 summary TEXT NOT NULL,
 tagline TEXT NOT NULL,
 poster TEXT NOT NULL,
 backdrop TEXT NOT NULL,
 PRIMARY KEY(show_key,account_scope)
);
`)
	store.Register("catalog", 113, `
ALTER TABLE catalog_resolved_order ADD COLUMN primary_provider TEXT NOT NULL DEFAULT '';
ALTER TABLE catalog_resolved_order ADD COLUMN primary_kind TEXT NOT NULL DEFAULT '';
`)
}

type orderAccountScopeKey struct{}
type publishResolvedOrderKey struct{}
type editOrderOverrideKey struct{}
type expectedOrderOverrideKey struct{}
type canonicalTreeRefreshKey struct{}
type publishedOrderPrimaryKey struct{}
type plexShowPublicationKey struct{}
type publishedShowRefKey struct{}

func metadataScope(source core.MetadataSource) string {
	if account, ok := source.(interface{ MetadataScope() string }); ok {
		return account.MetadataScope()
	}
	return ""
}

func orderAccountScope(ctx context.Context) string {
	s, _ := ctx.Value(orderAccountScopeKey{}).(string)
	return s
}

func (c *Catalog) bindOrderAccount(ctx context.Context, source core.MetadataSource) context.Context {
	return context.WithValue(ctx, orderAccountScopeKey{}, metadataScope(source))
}

func (c *Catalog) checkOrderAccount(ctx context.Context, source core.MetadataSourceID) error {
	if source != core.MetadataPlex {
		return nil
	}
	provider := c.metadataSources.Get(source)
	if provider == nil || !provider.Configured() || orderAccountScope(ctx) == "" || metadataScope(provider) != orderAccountScope(ctx) {
		return core.ErrNotAvailable
	}
	return nil
}

func scopedProviderID(ctx context.Context, source core.MetadataSourceID, id string) string {
	if source == core.MetadataPlex {
		return orderAccountScope(ctx) + "/" + id
	}
	return id
}

func writeResolvedOrder(ctx context.Context, tx *sql.Tx, show core.RatingKey, order core.EpisodeOrder) error {
	primary, _ := ctx.Value(publishedOrderPrimaryKey{}).(core.EpisodeOrder)
	_, err := tx.ExecContext(ctx, `INSERT INTO catalog_resolved_order(show_key,provider,order_kind,account_scope,primary_provider,primary_kind)
 VALUES(?,?,?,?,?,?) ON CONFLICT(show_key) DO UPDATE SET provider=excluded.provider,order_kind=excluded.order_kind,
 account_scope=excluded.account_scope,primary_provider=excluded.primary_provider,primary_kind=excluded.primary_kind`,
		show, order.Source, order.Kind, orderAccountScope(ctx), primary.Source, primary.Kind)
	return err
}

func writeOrderSelection(ctx context.Context, tx *sql.Tx, show core.RatingKey, order core.EpisodeOrder) error {
	if expected, ok := ctx.Value(expectedOrderOverrideKey{}).(core.EpisodeOrder); ok {
		var current core.EpisodeOrder
		err := tx.QueryRowContext(ctx, `SELECT provider,order_kind FROM catalog_episode_order WHERE show_key=?`, show).Scan(&current.Source, &current.Kind)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if current != expected {
			return core.ErrNotAvailable
		}
	}
	if override, ok := ctx.Value(editOrderOverrideKey{}).(core.EpisodeOrder); ok {
		if override.Source == "" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_episode_order WHERE show_key=?`, show); err != nil {
				return err
			}
		} else if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_episode_order(show_key,provider,order_kind) VALUES(?,?,?)
 ON CONFLICT(show_key) DO UPDATE SET provider=excluded.provider,order_kind=excluded.order_kind`,
			show, override.Source, override.Kind); err != nil {
			return err
		}
	}
	if ctx.Value(publishResolvedOrderKey{}) != nil {
		return writeResolvedOrder(ctx, tx, show, order)
	}
	return nil
}

func (c *Catalog) finishOrderPublication(ctx context.Context, tx *sql.Tx, show core.RatingKey, order core.EpisodeOrder) error {
	if err := writeOrderSelection(ctx, tx, show, order); err != nil {
		return err
	}
	if err := c.checkOrderAccount(ctx, order.Source); err != nil {
		return err
	}
	if ref, ok := ctx.Value(publishedShowRefKey{}).(core.ProviderRef); ok && order.Source == ref.Source {
		key, err := putSourceIdentity(ctx, tx, core.KindShow, ref.Source, scopedProviderID(ctx, ref.Source, ref.ID), show, c.now().Unix())
		if err != nil {
			return err
		}
		if key != show {
			return core.ErrMetadataIdentity
		}
	}
	if fields, ok := ctx.Value(plexShowPublicationKey{}).(*core.Title); ok && order.Source == core.MetadataPlex {
		if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_plex_show_snapshot(show_key,account_scope,title,summary,tagline,poster,backdrop)
 VALUES(?,?,?,?,?,?,?) ON CONFLICT(show_key,account_scope) DO UPDATE SET title=excluded.title, summary=excluded.summary,
 tagline=excluded.tagline,poster=excluded.poster,backdrop=excluded.backdrop`, show, orderAccountScope(ctx),
			fields.Title, fields.Summary, fields.Tagline, fields.PosterPath, fields.BackdropPath); err != nil {
			return err
		}
		if err := c.checkOrderAccount(ctx, order.Source); err != nil {
			return err
		}
	}
	return c.commitOrderWrite(tx)
}

func sourceDefaultOrder(source core.MetadataSource) core.EpisodeOrder {
	if source == nil {
		return core.EpisodeOrder{}
	}
	caps := source.Capabilities()
	if !caps.Shows {
		return core.EpisodeOrder{}
	}
	if slices.Contains(caps.EpisodeOrders, core.OrderAired) {
		return core.EpisodeOrder{Source: source.ID(), Kind: core.OrderAired}
	}
	for _, kind := range caps.EpisodeOrders {
		if kind != "" && kind != "group:*" {
			return core.EpisodeOrder{Source: source.ID(), Kind: kind}
		}
	}
	return core.EpisodeOrder{}
}

func (c *Catalog) fallbackOrderIDs() []string {
	if ids := c.config().MetadataFallbacks; ids != nil {
		return ids
	}
	return []string{string(core.MetadataTMDB), string(core.MetadataTVDB), string(core.MetadataPlex)}
}

func (c *Catalog) orderCandidates(override, primary core.EpisodeOrder) []core.EpisodeOrder {
	var out []core.EpisodeOrder
	appendOrder := func(o core.EpisodeOrder) {
		src := c.metadataSources.Get(o.Source)
		if src != nil && src.Configured() && validSourceOrder(src, o.Kind) && !slices.Contains(out, o) {
			out = append(out, o)
		}
	}
	appendOrder(override)
	appendOrder(primary)
	for _, id := range c.fallbackOrderIDs() {
		appendOrder(sourceDefaultOrder(c.metadataSources.Get(core.MetadataSourceID(id))))
	}
	return out
}

// selectedOrderSQL supplies the same published selection to endpoints which
// must admit and count children before paging. The input is a SQL identifier;
// live source IDs and account scopes are quoted literals, never SQL syntax.
//
// Every table here carries an alias of its own. The input names the caller's
// row, often as t, and a table called t in here would answer it with itself.
//
// Each choice carries its rank as fixed-width text, and the best choice is
// the minimum of rank and value together. One rank never holds two different
// orders: the published order and the manifest each have one row per key, and
// the two rows a TMDB fallback can produce name the same order. Sorting the
// choices instead would put a sort in the plan of every listing that asks,
// once for each of its rows.
func (c *Catalog) selectedOrderSQL(show string) string {
	quoted := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	fallbacks := c.fallbackOrderIDs()
	width := len(strconv.Itoa(len(fallbacks) + 3))
	rank := func(n int) string { return fmt.Sprintf("'%0*d'", width, n) }
	usable := func(source core.MetadataSource, alias string) string {
		predicate := alias + ".provider=" + quoted(string(source.ID()))
		if source.ID() == core.MetadataPlex {
			scope := metadataScope(source)
			if scope == "" {
				return "1=0"
			}
			predicate += " AND " + alias + ".account_scope=" + quoted(scope)
		}
		return "(" + predicate + ")"
	}
	var approved, approvedManifest []string
	for _, source := range c.metadataSources.Configured() {
		approved = append(approved, usable(source, "order_choice"))
		approvedManifest = append(approvedManifest, usable(source, "order_layout"))
	}
	available := "1=0"
	if len(approved) > 0 {
		available = "(" + strings.Join(approved, " OR ") + ")"
	}
	q := `SELECT order_choice.show_key AS show_key,order_choice.provider AS provider,order_choice.order_kind AS order_kind,` + rank(1) + ` AS choice_rank
 FROM catalog_resolved_order order_choice WHERE order_choice.show_key=` + show + ` AND ` + available + `
 UNION ALL SELECT order_show.key,'manual','aired',` + rank(0) + ` FROM catalog_titles order_show
 WHERE order_show.key=` + show + ` AND order_show.manual_type='show'`
	if len(approvedManifest) != 0 {
		q += ` UNION ALL SELECT order_layout.show_key,order_layout.provider,order_layout.order_kind,` + rank(2) + ` FROM catalog_resolved_order order_choice
 JOIN catalog_order_manifest order_layout ON order_layout.show_key=order_choice.show_key
 AND order_layout.provider=order_choice.primary_provider AND order_layout.order_kind=order_choice.primary_kind
 WHERE order_choice.show_key=` + show + ` AND (` + strings.Join(approvedManifest, " OR ") + `)`
	}
	for i, id := range fallbacks {
		source := c.metadataSources.Get(core.MetadataSourceID(id))
		order := sourceDefaultOrder(source)
		if order.Source == "" || !source.Configured() {
			continue
		}
		priority := rank(i + 3)
		q += ` UNION ALL SELECT order_layout.show_key,order_layout.provider,order_layout.order_kind,` + priority + ` FROM catalog_order_manifest order_layout
 WHERE order_layout.show_key=` + show + ` AND ` + usable(source, "order_layout") + ` AND order_layout.order_kind=` + quoted(order.Kind)
		if order == tmdbAired {
			// A packed show key is its TMDB identity: the mirror under it
			// is TMDB's whether or not the row repeats the number.
			q += ` UNION ALL SELECT order_show.key,'tmdb','aired',` + priority + ` FROM catalog_titles order_show
 WHERE order_show.key=` + show + ` AND order_show.key<2900000000000000`
		}
	}
	if c.config().MetadataFallbacks == nil {
		// Pre-publication local mirrors don't require the provider to be
		// online to read episodes already stored. This does not bypass an
		// explicit fallback policy or revive a withdrawn resolved order.
		q += ` UNION ALL SELECT order_show.key,'tmdb','aired',` + rank(len(fallbacks)+3) + ` FROM catalog_titles order_show
 WHERE order_show.key=` + show + ` AND order_show.key<2900000000000000
 AND NOT EXISTS(SELECT 1 FROM catalog_resolved_order order_choice WHERE order_choice.show_key=order_show.key)`
	}
	value := func(column string) string {
		return `SUBSTR(MIN(choice_rank||` + column + `),` + strconv.Itoa(width+1) + `) AS ` + column
	}
	return `SELECT MIN(show_key) AS show_key,` + value("provider") + `,` + value("order_kind") + `
 FROM (` + q + `) choices HAVING COUNT(*)>0`
}

func (c *Catalog) alternateOrderSQL(show string) string {
	return `SELECT show_key,provider,order_kind FROM (` + c.selectedOrderSQL(show) + `) selected
 WHERE provider<>'tmdb' OR order_kind<>'aired' OR show_key>=2900000000000000`
}

func (c *Catalog) selectedOrderValueSQL(show string) string {
	return `COALESCE((SELECT provider||'/'||order_kind FROM (` + c.selectedOrderSQL(show) + `) current_order),'')`
}

func parsePublishedOrder(value string) core.EpisodeOrder {
	provider, kind, _ := strings.Cut(value, "/")
	return core.EpisodeOrder{Source: core.MetadataSourceID(provider), Kind: kind}
}

func (c *Catalog) effectiveChildSQL(alias string, episode bool, seasonKey string) string {
	selected := c.alternateOrderSQL(alias + ".show_key")
	match := "m.season_key=" + alias + ".key"
	// Each joined table states its own condition. SQLite has no form that
	// takes two tables before the first ON.
	const onChosen = ` ON m.show_key=chosen.show_key AND m.provider=chosen.provider AND m.order_kind=chosen.order_kind`
	from := "catalog_order_seasons m" + onChosen
	canonical := canonicalSeason(alias)
	if episode {
		from = `catalog_order_episodes m` + onChosen + `
 JOIN catalog_order_seasons os ON os.show_key=m.show_key AND os.provider=m.provider AND os.order_kind=m.order_kind AND os.season=m.season`
		match = "m.episode_key=" + alias + ".key"
		canonical = canonicalEpisode(alias) + " AND " + canonicalSeasonMembership(alias)
		if seasonKey != "" {
			match += " AND os.season_key=" + seasonKey
			canonical += " AND (3000000000000000+" + alias + ".show_tmdb*10000+" + alias + ".season)=" + seasonKey
		}
	}
	return `((EXISTS(SELECT 1 FROM (` + c.selectedOrderSQL(alias+".show_key") + `) canonical_order
 WHERE canonical_order.provider='tmdb' AND canonical_order.order_kind='aired' AND canonical_order.show_key<2900000000000000) AND ` + canonical + `)
 OR EXISTS(SELECT 1 FROM (` + selected + `) chosen JOIN ` + from + ` WHERE ` + match + `))`
}

func (c *Catalog) ParentViewedStampSQL() string {
	return `COALESCE((SELECT MAX(w.last_viewed_at) FROM catalog_titles ep
 JOIN state_watch w ON w.rating_key=ep.key AND w.user_id=viewer.id
 WHERE ep.type='episode' AND ep.show_key=CASE WHEN parents.is_parent=2
 THEN COALESCE((SELECT NULLIF(p.show_key,0) FROM catalog_titles p WHERE p.key=parents.key),2000000000000000+CAST((parents.key-3000000000000000)/10000 AS BIGINT))
 ELSE parents.key END
 AND ((parents.is_parent=2 AND ` + c.effectiveChildSQL("ep", true, "parents.key") + `)
 OR (parents.is_parent=1 AND ` + c.effectiveChildSQL("ep", true, "") + `))),0)`
}

func (c *Catalog) storedEpisodeAdmission(f core.Filter) string {
	var season string
	if f.EpisodeSeasonKey != 0 {
		season = strconv.FormatInt(int64(f.EpisodeSeasonKey), 10)
	}
	return c.effectiveChildSQL("e", true, season)
}

func (c *Catalog) selectedEpisodeAirSQL(alias string) string {
	selected := c.alternateOrderSQL(alias + ".show_key")
	raw := `CASE WHEN ` + alias + `.release_known=1 THEN ` + alias + `.released_ts END`
	date := `CASE WHEN chosen.provider='manual' OR EXISTS(SELECT 1 FROM catalog_title_overrides d WHERE d.key=` +
		alias + `.key AND d.field='releaseDate') THEN ` + raw + ` ELSE ` + c.scheduleDateSQL("n.air_date") + ` END`
	return `(CASE WHEN EXISTS(` + selected + `) THEN (SELECT ` + date + ` FROM (` + selected + `) chosen
 JOIN catalog_order_episodes n ON n.show_key=chosen.show_key AND n.provider=chosen.provider AND n.order_kind=chosen.order_kind
 WHERE n.episode_key=` + alias + `.key LIMIT 1) ELSE ` + raw + ` END)`
}

func (c *Catalog) selectedSeasonListableSQL(alias string, now int64) string {
	selected := c.alternateOrderSQL(alias + ".show_key")
	return `(CASE WHEN EXISTS(` + selected + `) THEN EXISTS(SELECT 1 FROM (` + selected + `) chosen
 JOIN catalog_order_seasons n ON n.show_key=chosen.show_key AND n.provider=chosen.provider AND n.order_kind=chosen.order_kind
 WHERE n.season_key=` + alias + `.key AND (n.episode_count<>0 OR chosen.provider='manual')
 AND (n.air_date='' OR ` + c.scheduleDateSQL("n.air_date") + `<=` + strconv.FormatInt(now, 10) + `))
 ELSE (` + c.seasonDates(alias, now).listable + `) END)`
}

// IsPublishedChild separates metadata discovery from direct playback/history,
// which may still look up a retained key.
func (c *Catalog) IsPublishedChild(ctx context.Context, key core.RatingKey) (bool, error) {
	var found bool
	err := c.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM catalog_titles t WHERE t.key=? AND `+
		c.effectiveChildSQL("t", key.Kind() == core.KindEpisode, "")+`)`, key).Scan(&found)
	return found, err
}

// PublishedEpisodes checks all endpoints in a request in one membership query.
func (c *Catalog) PublishedEpisodes(ctx context.Context, keys ...core.RatingKey) (map[core.RatingKey]bool, error) {
	active := make(map[core.RatingKey]bool, len(keys))
	episodes := make([]core.RatingKey, 0, len(keys))
	for _, key := range keys {
		if key.Kind() == core.KindEpisode && !key.IsPluginKey() {
			episodes = append(episodes, key)
		}
	}
	if len(episodes) == 0 {
		return active, nil
	}
	member, args := c.keyMembership("t.key", false, episodes)
	rows, err := c.db.QueryContext(ctx, `SELECT t.key FROM catalog_titles t WHERE `+
		member+` AND `+c.effectiveChildSQL("t", true, ""), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		active[key] = true
	}
	return active, rows.Err()
}

func (c *Catalog) refreshSelectedOrder(ctx context.Context, show *core.Title, override, primary core.EpisodeOrder, tree bool) error {
	ctx = core.WithMetadataRefresh(ctx)
	ctx = context.WithValue(ctx, publishedOrderPrimaryKey{}, primary)
	var unavailable error
	for _, order := range c.orderCandidates(override, primary) {
		source := c.metadataSources.Get(order.Source)
		work := c.bindOrderAccount(ctx, source)
		work = context.WithValue(work, publishResolvedOrderKey{}, true)
		if order == tmdbAired && !show.Key.Allocated() && show.IDs.TMDB > 0 {
			_, err := c.refreshTitle(context.WithValue(work, canonicalTreeRefreshKey{}, true), show.Key, true, tree)
			if err == nil {
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			unavailable = errors.Join(unavailable, err)
			continue
		}
		ref, err := c.resolveProviderShow(work, show, source, false)
		var seasons []core.SeasonSummary
		if err == nil && order.Source == core.MetadataPlex {
			var fields *core.Title
			fields, err = source.Lookup(work, ref)
			if err == nil && (fields == nil || fields.Type != core.TypeShow || fields.Adult || !matchIdentity(show.IDs, fields.IDs).compatible()) {
				err = core.ErrMetadataIdentity
			}
			if err == nil {
				work = context.WithValue(work, plexShowPublicationKey{}, fields)
			}
		}
		if err == nil {
			work = context.WithValue(work, publishedShowRefKey{}, ref)
			seasons, err = source.Seasons(work, ref, order)
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			unavailable = errors.Join(unavailable, err)
			continue
		}
		if tree {
			episodes := make(map[int][]core.EpisodeDetail, len(seasons))
			for _, season := range seasons {
				episodes[season.Season], err = core.MetadataSeasonEpisodes(work, source, ref, order, season)
				if err != nil {
					break
				}
			}
			if err == nil {
				err = c.storeOrderTree(work, show, order, seasons, episodes)
			}
		} else {
			err = c.storeOrderManifest(work, show, order, seasons)
		}
		if err == nil {
			if tree {
				c.cacheReleaseCrosswalk(work, show, order)
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		unavailable = errors.Join(unavailable, err)
	}
	return errors.Join(core.ErrNotAvailable, unavailable)
}

// RefreshEpisodeOrder publishes season headers during an explicit library
// refresh. RefreshTitleTree is the full-show operation.
func (c *Catalog) RefreshEpisodeOrder(ctx context.Context, show core.RatingKey) error {
	t, err := c.storedTitle(ctx, show)
	if err != nil {
		return err
	}
	if t.Type != core.TypeShow || t.ManualType == "show" {
		return nil
	}
	effective, err := c.episodeOrderPolicy(ctx, t)
	if err != nil {
		return err
	}
	ctx = context.WithValue(ctx, expectedOrderOverrideKey{}, effective.Override)
	return c.refreshSelectedOrder(ctx, t, effective.Override, effective.LibraryDefault, false)
}
