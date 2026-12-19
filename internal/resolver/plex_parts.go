package resolver

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/partids"
	"github.com/braedonsaunders/ether/internal/store"
)

// Live and complete indexer answers publish their exact, normalized IDs
// before exposing the answer to detail readers. Availability observation is
// asynchronous and intentionally skips some otherwise selectable releases.
func (s *Service) publishSearchParts(key core.RatingKey, results []core.Release) bool {
	if s.db == nil || !key.Valid() || len(results) == 0 {
		return true
	}
	ids := make([]string, 0, len(results))
	for _, release := range results {
		if !isNativeLocalFile(release) {
			ids = append(ids, release.ID)
		}
	}
	ctx, cancel := context.WithTimeout(s.bgCtx, time.Second)
	defer cancel()
	if err := partids.Publish(ctx, s.db, key, ids); err != nil {
		s.log.Warn("publish search release Parts", "err", err)
		return false
	}
	return true
}

func init() {
	const component = "resolver_plex_parts"
	store.RegisterAfter(component, "resolver", "plex_release_parts")
	const backfill = `
	INSERT INTO plex_release_parts(rating_key,release_id)
		SELECT rating_key,release_id FROM resolver_pins WHERE release_id<>''
		UNION SELECT rating_key,release_id FROM resolver_viewer_choices WHERE scope='title' AND release_id<>''
		UNION SELECT rating_key,release_id FROM resolver_history WHERE release_id<>'' AND rating_key>0
		ON CONFLICT(rating_key,release_id) DO NOTHING;`
	sqlite, postgres := backfill, backfill+`
	CREATE FUNCTION resolver_publish_plex_part() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN
		INSERT INTO plex_release_parts(rating_key,release_id) VALUES(NEW.rating_key,NEW.release_id)
			ON CONFLICT(rating_key,release_id) DO NOTHING;
		RETURN NEW;
	END; $$;`
	for _, table := range []string{"resolver_pins", "resolver_viewer_choices", "resolver_history"} {
		when := "NEW.release_id<>'' AND NEW.rating_key>0"
		if table == "resolver_viewer_choices" {
			when += " AND NEW.scope='title'"
		}
		sqlite += `
		CREATE TRIGGER ` + table + `_plex_part_insert AFTER INSERT ON ` + table + `
			WHEN ` + when + ` BEGIN
				INSERT INTO plex_release_parts(rating_key,release_id) VALUES(NEW.rating_key,NEW.release_id)
					ON CONFLICT(rating_key,release_id) DO NOTHING;
			END;
		CREATE TRIGGER ` + table + `_plex_part_update AFTER UPDATE OF rating_key,release_id ON ` + table + `
			WHEN ` + when + ` AND (NEW.rating_key<>OLD.rating_key OR NEW.release_id<>OLD.release_id) BEGIN
				INSERT INTO plex_release_parts(rating_key,release_id) VALUES(NEW.rating_key,NEW.release_id)
					ON CONFLICT(rating_key,release_id) DO NOTHING;
			END;`
		postgres += `
		CREATE TRIGGER ` + table + `_plex_part_insert AFTER INSERT ON ` + table + `
			FOR EACH ROW WHEN (` + when + `) EXECUTE FUNCTION resolver_publish_plex_part();
		CREATE TRIGGER ` + table + `_plex_part_update AFTER UPDATE OF rating_key,release_id ON ` + table + `
			FOR EACH ROW WHEN (` + when + ` AND (NEW.rating_key<>OLD.rating_key OR NEW.release_id<>OLD.release_id))
			EXECUTE FUNCTION resolver_publish_plex_part();`
	}
	store.Register(component, 1, sqlite)
	store.RegisterDialect(component, 1, store.Postgres, postgres)
}
