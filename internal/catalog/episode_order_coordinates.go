package catalog

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const ddl = `
CREATE TABLE catalog_order_coordinates (
 show_key BIGINT NOT NULL,
 provider TEXT NOT NULL,
 order_kind TEXT NOT NULL,
 episode_key BIGINT NOT NULL,
 season INTEGER NOT NULL,
 episode INTEGER NOT NULL,
 PRIMARY KEY(show_key,provider,order_kind,episode_key)
);
CREATE TABLE catalog_order_coordinate_backfill (id INTEGER PRIMARY KEY, last_show BIGINT NOT NULL);
INSERT INTO catalog_order_coordinate_backfill(id,last_show) VALUES(1,0);
`
	const remove = `DELETE FROM catalog_order_coordinates
 WHERE show_key=OLD.show_key AND provider=OLD.provider AND order_kind=OLD.order_kind AND episode_key=OLD.episode_key;`
	const insert = `INSERT INTO catalog_order_coordinates(show_key,provider,order_kind,episode_key,season,episode)
 VALUES(NEW.show_key,NEW.provider,NEW.order_kind,NEW.episode_key,NEW.season,NEW.episode)
 ON CONFLICT(show_key,provider,order_kind,episode_key) DO UPDATE SET season=excluded.season,episode=excluded.episode;`
	store.Register("catalog", 110, ddl+`
CREATE TRIGGER catalog_order_coordinate_insert AFTER INSERT ON catalog_order_episodes BEGIN `+insert+` END;
CREATE TRIGGER catalog_order_coordinate_update AFTER UPDATE OF show_key,provider,order_kind,episode_key,season,episode
 ON catalog_order_episodes BEGIN `+remove+insert+` END;
CREATE TRIGGER catalog_order_coordinate_delete AFTER DELETE ON catalog_order_episodes BEGIN `+remove+` END;
`)
	store.RegisterDialect("catalog", 110, store.Postgres, ddl+`
CREATE FUNCTION ether_sync_order_coordinate() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP<>'INSERT' THEN `+remove+` END IF;
 IF TG_OP<>'DELETE' THEN `+insert+` END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_order_coordinate_change AFTER INSERT OR DELETE OR UPDATE OF
 show_key,provider,order_kind,episode_key,season,episode ON catalog_order_episodes
 FOR EACH ROW EXECUTE FUNCTION ether_sync_order_coordinate();
`)
	store.RegisterLocalTable("catalog_order_coordinates")
	store.RegisterLocalTable("catalog_order_coordinate_backfill")
	store.RegisterRestore("catalog_order_coordinates", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO catalog_order_coordinate_backfill(id,last_show)
 VALUES(1,0) ON CONFLICT(id) DO UPDATE SET last_show=0`)
			return err
		}, nil
	}, "catalog_order_coordinates", "catalog_order_coordinate_backfill")
}

// BackfillEpisodeOrderCoordinates publishes one bounded range of shows at a
// time. The cursor and coordinates commit together. During the backfill the
// reader can use the same indexed source row when a coordinate is absent.
func (c *Catalog) BackfillEpisodeOrderCoordinates(ctx context.Context) error {
	for {
		var done bool
		_, err := c.runWriteChunk(ctx, 0, func(ctx context.Context, tx *sql.Tx) error {
			if err := store.LockKey(ctx, store.DialectOf(c.db), tx, "catalog-order-coordinate-backfill"); err != nil {
				return err
			}
			var last, end int64
			err := tx.QueryRowContext(ctx, "SELECT last_show FROM catalog_order_coordinate_backfill WHERE id=1").Scan(&last)
			if err == sql.ErrNoRows {
				done = true
				return nil
			}
			if err != nil {
				return err
			}
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(show_key),0) FROM (
 SELECT DISTINCT show_key FROM catalog_order_episodes WHERE show_key>? ORDER BY show_key LIMIT 32
 ) AS batch`, last).Scan(&end); err != nil {
				return err
			}
			if end == 0 {
				_, err := tx.ExecContext(ctx, "DELETE FROM catalog_order_coordinate_backfill WHERE id=1")
				done = err == nil
				return err
			}
			// A concurrent write's trigger owns the current coordinate.
			lock := ""
			if store.DialectOf(c.db) == store.Postgres {
				lock = " FOR SHARE"
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_order_coordinates(show_key,provider,order_kind,episode_key,season,episode)
 SELECT show_key,provider,order_kind,episode_key,season,episode FROM catalog_order_episodes WHERE show_key>? AND show_key<=?`+lock+`
 ON CONFLICT(show_key,provider,order_kind,episode_key) DO NOTHING`, last, end); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, "UPDATE catalog_order_coordinate_backfill SET last_show=? WHERE id=1", end)
			return err
		})
		if err != nil || done {
			return err
		}
	}
}
