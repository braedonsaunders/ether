package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("catalog", 110, `
CREATE TABLE catalog_canonical_child (key BIGINT PRIMARY KEY, active INTEGER NOT NULL);
`)
}

// Packed keys are legacy defaults, not proof of current membership. Keep
// retired keys for history, and explicitly admit new allocated canonical keys.
func canonicalChild(alias, packed string) string {
	return `COALESCE((SELECT cm.active FROM catalog_canonical_child cm WHERE cm.key=` + alias + `.key),
 CASE WHEN ` + alias + `.key<` + packed + ` THEN 1 ELSE 0 END)=1`
}

func canonicalEpisode(alias string) string { return canonicalChild(alias, "5000000000000000") }
func canonicalSeason(alias string) string  { return canonicalChild(alias, "3900000000000000") }

func setCanonicalChild(ctx context.Context, tx *sql.Tx, key core.RatingKey, active int) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO catalog_canonical_child(key,active) VALUES(?,?)
 ON CONFLICT(key) DO UPDATE SET active=excluded.active`, key, active)
	return err
}

// Resolve by TMDB episode ID under the show lock. A reused coordinate is
// never allowed to overwrite the previous occupant's title or watch key.
func canonicalEpisodeKeys(ctx context.Context, tx *sql.Tx, show *core.Title, rows []core.Title, now int64) error {
	existing, err := tx.QueryContext(ctx, `SELECT key,tmdb_id FROM catalog_titles WHERE show_key=? AND type='episode'`, show.Key)
	if err != nil {
		return err
	}
	occupied := map[core.RatingKey]bool{}
	byID := map[int64][]core.RatingKey{}
	for existing.Next() {
		var key core.RatingKey
		var id int64
		if err := existing.Scan(&key, &id); err != nil {
			existing.Close()
			return err
		}
		occupied[key] = true
		if id > 0 && id != show.IDs.TMDB {
			byID[id] = append(byID[id], key)
		}
	}
	err = existing.Err()
	existing.Close()
	if err != nil {
		return err
	}
	used := map[core.RatingKey]bool{}
	coordinates := map[core.EpisodeNumber]bool{}
	for i := range rows {
		t := &rows[i]
		number := core.EpisodeNumber{Season: t.Season, Episode: t.Episode}
		if t.IDs.TMDB <= 0 || t.IDs.TMDB == show.IDs.TMDB || coordinates[number] {
			return core.ErrMetadataIdentity
		}
		coordinates[number] = true
		id := strconv.FormatInt(t.IDs.TMDB, 10)
		preferred := t.Key
		if occupied[preferred] {
			preferred = 0
		}
		if matches := byID[t.IDs.TMDB]; len(matches) == 1 {
			preferred = matches[0]
		}
		if preferred != 0 && !occupied[preferred] {
			var referenced bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM state_watch WHERE rating_key=?)
 OR EXISTS(SELECT 1 FROM state_history WHERE rating_key=?)`, preferred, preferred).Scan(&referenced); err != nil {
				return err
			}
			if referenced {
				preferred = 0
			}
		}
		key, err := putSourceIdentity(ctx, tx, core.KindEpisode, core.MetadataTMDB, id, preferred, now)
		if err != nil {
			return err
		}
		var actualShow core.RatingKey
		var actualID int64
		if occupied[key] {
			if err := tx.QueryRowContext(ctx, `SELECT show_key,tmdb_id FROM catalog_titles WHERE key=?`, key).Scan(&actualShow, &actualID); err != nil {
				return err
			}
			if actualShow != show.Key || actualID != t.IDs.TMDB {
				return core.ErrMetadataIdentity
			}
		} else {
			// putSourceIdentity may return a migrated binding instead of
			// preferred. A missing title cannot corroborate a historical key.
			var conflicted bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM catalog_titles WHERE key=?)
 OR EXISTS(SELECT 1 FROM state_watch WHERE rating_key=?)
 OR EXISTS(SELECT 1 FROM state_history WHERE rating_key=?)`, key, key, key).Scan(&conflicted); err != nil {
				return err
			}
			if conflicted {
				return core.ErrMetadataIdentity
			}
		}
		if used[key] {
			return fmt.Errorf("catalog: duplicate TMDB episode identity")
		}
		used[key], t.Key = true, key
	}
	return nil
}

func (c *Catalog) storeCanonicalSeason(ctx context.Context, show *core.Title, header core.Title, episodes []core.Title, opts upsertOpts) error {
	release, err := c.acquireOrderPublication(ctx, core.MetadataTMDB)
	if err != nil {
		return err
	}
	defer release()
	tx, err := c.beginOrderWrite(ctx, show.Key)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := c.writeCanonicalSeason(ctx, tx, show, header, episodes, opts); err != nil {
		return err
	}
	return c.commitOrderWrite(tx)
}

func (c *Catalog) writeCanonicalSeason(ctx context.Context, tx *sql.Tx, show *core.Title, header core.Title, episodes []core.Title, opts upsertOpts) error {
	now := c.now().Unix()
	if err := canonicalEpisodeKeys(ctx, tx, show, episodes, now); err != nil {
		return err
	}
	opts.postgres = store.DialectOf(c.db) == store.Postgres
	opts.region = c.config().Region
	items := make([]upsertItem, 0, len(episodes)+1)
	items = append(items, upsertItem{header, upsertOpts{detail: true, airDates: true, replaceMetadata: opts.replaceMetadata, postgres: opts.postgres}, nil})
	keep := make([]core.RatingKey, 0, len(episodes))
	for _, row := range episodes {
		if row.Key.Allocated() {
			if err := saveAllocatedAncestry(ctx, tx, row.Key, show.Key, header.Key, row.Season, row.Episode); err != nil {
				return err
			}
		}
		keep = append(keep, row.Key)
		items = append(items, upsertItem{t: row, o: opts})
	}
	for _, item := range items {
		if err := upsertOne(ctx, tx, item.t, item.o, now); err != nil {
			return err
		}
		if err := setCanonicalChild(ctx, tx, item.t.Key, 1); err != nil {
			return err
		}
	}
	if err := writeProviderEpisodeAir(ctx, tx, items); err != nil {
		return err
	}
	if err := invalidateReleaseCrosswalk(ctx, tx, show.Key, tmdbAired); err != nil {
		return err
	}
	return c.removeMissingChildren(ctx, tx, show.Key, &header.Season, keep)
}
