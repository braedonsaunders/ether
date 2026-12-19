package catalog

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

func (c *Catalog) refreshShowTree(ctx context.Context, client TMDB, show core.Title, details *tmdb.TVDetails) error {
	fresh, ok := client.(interface {
		SeasonDetailsFresh(context.Context, int64, int) (*tmdb.SeasonDetails, error)
	})
	if !ok {
		return core.ErrNotAvailable
	}
	type snapshot struct {
		header core.Title
		rows   []core.Title
	}
	var snapshots []snapshot
	seasons := make([]core.RatingKey, 0, len(details.Seasons))
	seen := map[int64]bool{}
	for _, season := range details.Seasons {
		if !episodeKeyFits(season.SeasonNumber, 0) {
			continue
		}
		sd, err := fresh.SeasonDetailsFresh(ctx, show.IDs.TMDB, season.SeasonNumber)
		if err != nil {
			return err
		}
		if sd == nil || sd.ID != season.ID || sd.SeasonNumber != season.SeasonNumber {
			return fmt.Errorf("catalog: invalid season details for %s", show.Key)
		}
		header, rows := c.canonicalSeasonTitles(&show, sd)
		for _, row := range rows {
			if seen[row.IDs.TMDB] {
				return core.ErrMetadataIdentity
			}
			seen[row.IDs.TMDB] = true
		}
		snapshots = append(snapshots, snapshot{header, rows})
		seasons = append(seasons, core.RatingKey(season.SeasonNumber))
	}
	opts := upsertOpts{browsable: c.meetsThreshold(show), detail: true, replaceMetadata: true}
	if err := c.upsertItems(ctx, []upsertItem{{t: show, o: opts}}, func(ctx context.Context, tx *sql.Tx) error {
		for _, s := range snapshots {
			if err := c.writeCanonicalSeason(ctx, tx, &show, s.header, s.rows, upsertOpts{airDates: true, replaceMetadata: true}); err != nil {
				return err
			}
		}
		if err := c.removeMissingChildren(ctx, tx, show.Key, nil, seasons); err != nil {
			return err
		}
		if err := writeCanonicalManifest(ctx, tx, show.Key, c.now().Unix()); err != nil {
			return err
		}
		return writeOrderSelection(ctx, tx, show.Key, tmdbAired)
	}); err != nil {
		return err
	}
	c.cacheReleaseCrosswalk(core.WithMetadataRefresh(ctx), &show, tmdbAired)
	return nil
}

func writeCanonicalManifest(ctx context.Context, tx *sql.Tx, show core.RatingKey, stamp int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO catalog_order_manifest(show_key,provider,order_kind,fetched_at,account_scope)
 VALUES(?,'tmdb','aired',?,'') ON CONFLICT(show_key,provider,order_kind) DO UPDATE SET fetched_at=excluded.fetched_at`, show, stamp)
	return err
}

// Withdraw canonical membership, preserving the row for history and other orders.
func (c *Catalog) removeMissingChildren(ctx context.Context, tx *sql.Tx, show core.RatingKey, season *int, keep []core.RatingKey) error {
	q := `INSERT INTO catalog_canonical_child(key,active) SELECT key,0 FROM catalog_titles
 WHERE show_key=? AND manual_type='' AND (type='season' AND ` + canonicalSeason("catalog_titles") + `
 OR type='episode' AND ` + canonicalEpisode("catalog_titles") + `)`
	args := []any{int64(show)}
	column := "season"
	if season != nil {
		q += ` AND type='episode' AND season=?`
		args = append(args, *season)
		column = "key"
	}
	if len(keep) > 0 {
		predicate, values := c.keyMembership(column, true, keep)
		q += " AND " + predicate
		args = append(args, values...)
	}
	result, err := tx.ExecContext(ctx, q+" ON CONFLICT(key) DO UPDATE SET active=0", args...)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	return invalidateReleaseCrosswalk(ctx, tx, show, tmdbAired)
}

// TitleTreeArtwork reads only the named title and its stored descendants.
func (c *Catalog) TitleTreeArtwork(ctx context.Context, key core.RatingKey) ([]string, error) {
	query := "SELECT poster,backdrop,still,logo FROM catalog_titles WHERE key=?"
	args := []any{int64(key)}
	if key.Kind() == core.KindShow {
		query += " UNION ALL SELECT poster,backdrop,still,logo FROM catalog_titles WHERE show_key=?"
		args = append(args, int64(key))
	}
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var paths []string
	for rows.Next() {
		var poster, backdrop, still, logo string
		if err := rows.Scan(&poster, &backdrop, &still, &logo); err != nil {
			return nil, err
		}
		paths = append(paths, poster, backdrop, still, logo)
	}
	return paths, rows.Err()
}

// TitleBindingsChanged invalidates catalogue reads affected by a rematch.
func (c *Catalog) TitleBindingsChanged(from, to core.RatingKey) {
	c.ownerIncludes.Lock()
	_, included := c.ownerIncludes.keys[from]
	if included {
		delete(c.ownerIncludes.keys, from)
		c.ownerIncludes.keys[to] = struct{}{}
	}
	bus := c.ownerIncludes.bus
	c.ownerIncludes.Unlock()
	c.writeGen.Add(1)
	if included {
		bus.Notify(from.String())
		bus.Notify(to.String())
	}
}
