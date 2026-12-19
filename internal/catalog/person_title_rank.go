package catalog

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const personTitleRankBackfill = `INSERT INTO catalog_person_title_rank (person_tmdb,key,type,popularity)
	SELECT DISTINCT cr.person_tmdb,t.key,t.type,t.popularity
	FROM catalog_credits cr JOIN catalog_titles t ON t.key=cr.key
	WHERE cr.person_tmdb>0 AND t.adult=0;`

func init() {
	// One entry per eligible (person, title), regardless of how many roles
	// the credit table records. The index serves top credits in popularity
	// order without sorting every title that credits the person.
	store.Register("catalog", 105, `
CREATE TABLE catalog_person_title_rank (
	person_tmdb INTEGER NOT NULL,
	key INTEGER NOT NULL,
	type TEXT NOT NULL,
	popularity REAL NOT NULL,
	PRIMARY KEY (key, person_tmdb)
) WITHOUT ROWID;
`+personTitleRankBackfill+`
CREATE INDEX catalog_person_title_rank_top ON catalog_person_title_rank(person_tmdb,popularity DESC,key,type);

CREATE TRIGGER catalog_person_title_rank_credit_insert AFTER INSERT ON catalog_credits
WHEN new.person_tmdb>0 BEGIN
	INSERT INTO catalog_person_title_rank (person_tmdb,key,type,popularity)
		SELECT new.person_tmdb,key,type,popularity FROM catalog_titles WHERE key=new.key AND adult=0
		ON CONFLICT(key,person_tmdb) DO NOTHING;
END;
CREATE TRIGGER catalog_person_title_rank_credit_delete AFTER DELETE ON catalog_credits
WHEN old.person_tmdb>0 BEGIN
	DELETE FROM catalog_person_title_rank WHERE key=old.key AND person_tmdb=old.person_tmdb
		AND NOT EXISTS (SELECT 1 FROM catalog_credits WHERE key=old.key AND person_tmdb=old.person_tmdb);
END;
CREATE TRIGGER catalog_person_title_rank_credit_update AFTER UPDATE OF key,person_tmdb ON catalog_credits
WHEN old.key<>new.key OR old.person_tmdb<>new.person_tmdb BEGIN
	DELETE FROM catalog_person_title_rank WHERE key=old.key AND person_tmdb=old.person_tmdb
		AND NOT EXISTS (SELECT 1 FROM catalog_credits WHERE key=old.key AND person_tmdb=old.person_tmdb);
	INSERT INTO catalog_person_title_rank (person_tmdb,key,type,popularity)
		SELECT new.person_tmdb,key,type,popularity FROM catalog_titles WHERE key=new.key AND adult=0 AND new.person_tmdb>0
		ON CONFLICT(key,person_tmdb) DO NOTHING;
END;
CREATE TRIGGER catalog_person_title_rank_title_insert AFTER INSERT ON catalog_titles
WHEN new.adult=0 BEGIN
	INSERT INTO catalog_person_title_rank (person_tmdb,key,type,popularity)
		SELECT person_tmdb,new.key,new.type,new.popularity FROM catalog_credits WHERE key=new.key AND person_tmdb>0
		ON CONFLICT(key,person_tmdb) DO UPDATE SET type=excluded.type,popularity=excluded.popularity;
END;
CREATE TRIGGER catalog_person_title_rank_title_delete AFTER DELETE ON catalog_titles BEGIN
	DELETE FROM catalog_person_title_rank WHERE key=old.key;
END;
CREATE TRIGGER catalog_person_title_rank_title_update AFTER UPDATE OF key,type,popularity,adult ON catalog_titles
WHEN old.key<>new.key OR old.type<>new.type OR old.popularity<>new.popularity OR old.adult<>new.adult BEGIN
	DELETE FROM catalog_person_title_rank WHERE key=old.key;
	INSERT INTO catalog_person_title_rank (person_tmdb,key,type,popularity)
		SELECT person_tmdb,new.key,new.type,new.popularity FROM catalog_credits WHERE key=new.key AND person_tmdb>0 AND new.adult=0
		ON CONFLICT(key,person_tmdb) DO NOTHING;
END;`)
	store.RegisterDialect("catalog", 105, store.Postgres, "")
	store.RegisterLocalTable("catalog_person_title_rank")
	store.RegisterRestore("catalog_person_title_rank", func(ctx context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		if store.RestoreDialect(ctx) != store.SQLite {
			return nil, nil
		}
		return rebuildPersonTitleRank, nil
	}, "catalog_person_title_rank")
}

func rebuildPersonTitleRank(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_person_title_rank`); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, personTitleRankBackfill)
	return err
}

func (c *Catalog) personCreditKeysSQL(person int64, types []core.MediaType, limit int) (string, []any) {
	if store.DialectOf(c.db) != store.SQLite {
		return personCreditKeysSQL(person, types, limit)
	}
	in, args := personTypeArgs(person, types)
	return `SELECT r.key,r.popularity FROM catalog_person_title_rank r
		CROSS JOIN catalog_titles t ON t.key=r.key
		WHERE r.person_tmdb=? AND r.type IN (` + in + `) AND t.adult=0 AND ` + searchWithoutAlias("r.key") + `
		ORDER BY r.popularity DESC,r.key LIMIT ?`, append(args, limit)
}
