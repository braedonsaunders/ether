package catalog

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const episodeLibraryCountTable = "catalog_episode_library_total"
const episodeParentCountTable = "catalog_episode_library_parent"
const seedEpisodeParents = "INSERT INTO catalog_episode_library_parent SELECT * FROM catalog_episode_library_source"
const totalEpisodeParents = "UPDATE catalog_episode_library_total SET known=(SELECT COALESCE(SUM(known*included),0) FROM catalog_episode_library_parent) WHERE id=1"

// Store the weighted total of ordinary catalogue shows and the first
// regular episode that can prove each show's airing. The request applies
// its own release, evidence, manual-library and hidden-title corrections.
func init() {
	const component = "catalog_episode_library_count"
	store.RegisterAfter(component, "catalog")
	const schema = `
CREATE TABLE catalog_episode_library_total(id BIGINT PRIMARY KEY, known BIGINT NOT NULL);
INSERT INTO catalog_episode_library_total VALUES(1,0);
CREATE TABLE catalog_episode_library_parent(show_key BIGINT PRIMARY KEY, known BIGINT NOT NULL, first_air BIGINT, included BIGINT NOT NULL);
CREATE INDEX catalog_episode_library_parent_air ON catalog_episode_library_parent(first_air,show_key) WHERE known>0 AND included=1;
CREATE VIEW catalog_episode_library_source AS
 SELECT a.show_key,a.known,
 (SELECT e.released_ts FROM catalog_titles e WHERE e.show_key=a.show_key
  AND e.type='episode' AND e.season>0 AND e.release_known=1 AND e.adult=0
  ORDER BY e.released_ts LIMIT 1) AS first_air,
 CASE WHEN t.type='show' AND t.browsable=1 AND t.adult=0 AND t.release_known=1 THEN 1 ELSE 0 END AS included
 FROM catalog_show_episodes a LEFT JOIN catalog_titles t ON t.key=a.show_key;
`
	refresh := func(condition string) string {
		return `INSERT INTO catalog_episode_library_parent SELECT show_key,known,first_air,included
 FROM catalog_episode_library_source WHERE ` + condition + `
 ON CONFLICT(show_key) DO UPDATE SET known=excluded.known, first_air=excluded.first_air, included=excluded.included
 WHERE catalog_episode_library_parent.known IS DISTINCT FROM excluded.known
 OR catalog_episode_library_parent.first_air IS DISTINCT FROM excluded.first_air
 OR catalog_episode_library_parent.included IS DISTINCT FROM excluded.included;`
	}
	const add = "UPDATE catalog_episode_library_total SET known=known+new.known*new.included WHERE id=1;"
	const remove = "UPDATE catalog_episode_library_total SET known=known-old.known*old.included WHERE id=1;"
	const change = "UPDATE catalog_episode_library_total SET known=known+new.known*new.included-old.known*old.included WHERE id=1;"
	const parentDelete = "DELETE FROM catalog_episode_library_parent WHERE show_key=old.show_key;"
	const fields = "type,browsable,adult,released_ts,show_key,season"
	const changed = `old.type IS DISTINCT FROM new.type OR old.browsable IS DISTINCT FROM new.browsable OR old.adult IS DISTINCT FROM new.adult
 OR (old.released_ts=0) IS DISTINCT FROM (new.released_ts=0) OR old.show_key IS DISTINCT FROM new.show_key
 OR (old.season>0) IS DISTINCT FROM (new.season>0)
 OR ((old.type='episode' OR new.type='episode') AND old.released_ts IS DISTINCT FROM new.released_ts)`
	store.Register(component, 1, schema+`
CREATE TRIGGER catalog_episode_library_total_insert AFTER INSERT ON catalog_episode_library_parent WHEN new.known*new.included<>0 BEGIN `+add+` END;
CREATE TRIGGER catalog_episode_library_total_delete AFTER DELETE ON catalog_episode_library_parent WHEN old.known*old.included<>0 BEGIN `+remove+` END;
CREATE TRIGGER catalog_episode_library_total_update AFTER UPDATE ON catalog_episode_library_parent
 WHEN old.known*old.included<>new.known*new.included BEGIN `+change+` END;
CREATE TRIGGER catalog_episode_library_weight_insert AFTER INSERT ON catalog_show_episodes BEGIN `+refresh("show_key=new.show_key")+` END;
CREATE TRIGGER catalog_episode_library_weight_update AFTER UPDATE OF known ON catalog_show_episodes BEGIN `+refresh("show_key=new.show_key")+` END;
CREATE TRIGGER catalog_episode_library_weight_delete AFTER DELETE ON catalog_show_episodes BEGIN `+parentDelete+` END;
CREATE TRIGGER catalog_episode_library_title_insert AFTER INSERT ON catalog_titles WHEN new.type IN ('episode','show')
 BEGIN `+refresh("show_key=CASE WHEN new.type='show' THEN new.key ELSE new.show_key END")+` END;
CREATE TRIGGER catalog_episode_library_title_delete AFTER DELETE ON catalog_titles WHEN old.type IN ('episode','show')
 BEGIN `+refresh("show_key=CASE WHEN old.type='show' THEN old.key ELSE old.show_key END")+` END;
CREATE TRIGGER catalog_episode_library_title_update AFTER UPDATE OF `+fields+` ON catalog_titles
 WHEN (old.type IN ('episode','show') OR new.type IN ('episode','show')) AND (`+changed+`) BEGIN `+
		refresh("show_key IN (CASE WHEN old.type='show' THEN old.key ELSE old.show_key END,CASE WHEN new.type='show' THEN new.key ELSE new.show_key END)")+` END;
`+refresh("true"))
	store.RegisterDialect(component, 1, store.Postgres, `
LOCK TABLE catalog_titles,catalog_show_episodes IN SHARE ROW EXCLUSIVE MODE;
`+schema+seedEpisodeParents+";"+totalEpisodeParents+";"+`
CREATE FUNCTION catalog_episode_library_delta() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF new.known*new.included<>0 THEN `+add+` END IF;
 ELSIF TG_OP='DELETE' THEN
  IF old.known*old.included<>0 THEN `+remove+` END IF;
 ELSIF old.known*old.included<>new.known*new.included THEN `+change+` END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_episode_library_total_delta AFTER INSERT OR DELETE OR UPDATE ON catalog_episode_library_parent
 FOR EACH ROW EXECUTE FUNCTION catalog_episode_library_delta();
CREATE FUNCTION catalog_episode_library_weight_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='DELETE' THEN `+parentDelete+` ELSE `+refresh("show_key=new.show_key")+` END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_episode_library_weight_change AFTER INSERT OR DELETE OR UPDATE OF known ON catalog_show_episodes
 FOR EACH ROW EXECUTE FUNCTION catalog_episode_library_weight_change();
CREATE FUNCTION catalog_episode_library_title_change() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE old_parent BIGINT; new_parent BIGINT;
BEGIN
 IF TG_OP<>'INSERT' AND old.type IN ('episode','show') THEN
  old_parent:=CASE WHEN old.type='show' THEN old.key ELSE old.show_key END;
 END IF;
 IF TG_OP<>'DELETE' AND new.type IN ('episode','show') THEN
  new_parent:=CASE WHEN new.type='show' THEN new.key ELSE new.show_key END;
 END IF;
 IF old_parent IS NOT NULL OR new_parent IS NOT NULL THEN
  `+refresh("show_key IN (old_parent,new_parent)")+`
 END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_episode_library_title_insert_delete AFTER INSERT OR DELETE ON catalog_titles
 FOR EACH ROW EXECUTE FUNCTION catalog_episode_library_title_change();
CREATE TRIGGER catalog_episode_library_title_update AFTER UPDATE OF `+fields+` ON catalog_titles
 FOR EACH ROW WHEN (`+changed+`) EXECUTE FUNCTION catalog_episode_library_title_change();
`)
	store.RegisterLocalTable(episodeLibraryCountTable)
	store.RegisterLocalTable(episodeParentCountTable)
	store.RegisterRestore(component, func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			if store.RestoreDialect(ctx) == store.Postgres {
				return store.RebuildPostgresRestoreTables(ctx, tx, []string{episodeParentCountTable},
					"TRUNCATE catalog_episode_library_parent", seedEpisodeParents, totalEpisodeParents)
			}
			return rebuildEpisodeLibraryCount(ctx, tx)
		}, nil
	}, episodeLibraryCountTable, episodeParentCountTable)
}

func rebuildEpisodeLibraryCount(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM catalog_episode_library_parent"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE catalog_episode_library_total SET known=0 WHERE id=1"); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, seedEpisodeParents)
	return err
}

// episodeLibraryKnown uses the published total for the plain parent filter.
// Series that could disagree with the tally are read by release date,
// stored first airing, explicit keys or the viewer's hidden-set index.
func (c *Catalog) episodeLibraryKnown(show core.Filter, where string, args []any) (string, []any, bool) {
	shapeFilter := show
	shapeFilter.GateShowAired = false
	shapeFilter.StepAsideProtocol, shapeFilter.StepAsideRevision = "", 0
	shape, ok := c.tallyShape(shapeFilter)
	if !ok || shape.ranked || shape.genre != "" || shape.country != "" || shape.studioNames != "" ||
		shape.years || shape.yearSet != nil || shape.first != nil {
		return "", nil, false
	}
	unsettled, unsettledArgs := c.tallyUnsettled(shape, show)
	if show.StepAsideProtocol != "" {
		unsettled += ` UNION ALL SELECT key FROM media_server_hidden WHERE protocol=? AND key>? AND key<?`
		unsettledArgs = append(unsettledArgs, show.StepAsideProtocol, showKeyStart, showKeyEnd)
	}
	if show.GateShowAired && show.ShowGateCutoff != 0 {
		// A settled series with an aired regular episode always passes the
		// gate. Recheck the others using the existing summary and evidence.
		// Both reads seek the first-air index: SQLite otherwise costs an
		// open-ended first_air range above a full read of the summary,
		// which has a row for every series with stored episodes.
		air := c.indexedBy("catalog_episode_library_parent_air")
		unsettled += ` UNION ALL SELECT show_key FROM catalog_episode_library_parent` + air + ` WHERE known>0 AND included=1 AND first_air IS NULL
			UNION ALL SELECT show_key FROM catalog_episode_library_parent` + air + ` WHERE known>0 AND included=1 AND first_air>?`
		unsettledArgs = append(unsettledArgs, gateNowTS(show, c.now().Unix()))
		if show.GatePolicy == "" {
			unsettled += ` UNION ALL SELECT key FROM catalog_titles WHERE type='show' AND released_ts>?`
			unsettledArgs = append(unsettledArgs, show.ShowGateCutoff)
		}
	}
	if c.playbackPins.Load() != nil {
		pins := c.pinSnapshot()
		if len(pins.keys) > 0 {
			unsettled += " UNION ALL SELECT key FROM catalog_titles WHERE key IN (" + joinInts(pins.keys) + ")"
		}
		if len(pins.shows) > 0 {
			unsettled += " UNION ALL SELECT key FROM catalog_titles WHERE key IN (" + joinInts(pins.shows) + ")"
		}
	}
	// Start from the exceptions and look up both rows by primary key.
	// Driving from the parent summary would still visit every admitted show.
	parentLookup := " CROSS JOIN catalog_episode_library_parent a ON a.show_key=u.key"
	if store.DialectOf(c.db) == store.Postgres {
		parentLookup = " CROSS JOIN LATERAL (SELECT * FROM catalog_episode_library_parent WHERE show_key=u.key LIMIT 1) a"
	}
	query := `SELECT known + COALESCE((
		SELECT SUM((CASE WHEN ` + where + ` THEN 1 ELSE 0 END - a.included) * a.known)
		FROM (SELECT DISTINCT key FROM (` + unsettled + `) candidates) u` + parentLookup + c.episodeCountShowJoin("a") + `
	),0) FROM catalog_episode_library_total WHERE id=1`
	return query, append(append([]any{}, args...), unsettledArgs...), true
}
