package availability

import (
	_ "github.com/braedonsaunders/ether/internal/partids"
	"github.com/braedonsaunders/ether/internal/store"
)

// Source descriptors and their numeric bindings become visible together.
func init() {
	const backfill = `
INSERT INTO plex_release_parts(rating_key,release_id)
  SELECT DISTINCT rating_key,id FROM availability_releases WHERE id<>'' ORDER BY rating_key,id
  ON CONFLICT(rating_key,release_id) DO NOTHING;`
	const component = "availability_plex_parts"
	store.RegisterAfter(component, "availability", "plex_release_parts")
	store.Register(component, 1, backfill+`
CREATE TRIGGER availability_plex_part_insert AFTER INSERT ON availability_releases
  WHEN NEW.id<>''
  BEGIN
    INSERT INTO plex_release_parts(rating_key,release_id) VALUES(NEW.rating_key,NEW.id)
      ON CONFLICT(rating_key,release_id) DO NOTHING;
  END;
CREATE TRIGGER availability_plex_part_rekey AFTER UPDATE OF rating_key,id ON availability_releases
  WHEN NEW.id<>'' AND (NEW.rating_key<>OLD.rating_key OR NEW.id<>OLD.id)
  BEGIN
    INSERT INTO plex_release_parts(rating_key,release_id) VALUES(NEW.rating_key,NEW.id)
      ON CONFLICT(rating_key,release_id) DO NOTHING;
  END;`)
	store.RegisterDialect(component, 1, store.Postgres, backfill+`
CREATE FUNCTION availability_plex_part_insert() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO plex_release_parts(rating_key,release_id) VALUES(NEW.rating_key,NEW.id)
      ON CONFLICT(rating_key,release_id) DO NOTHING;
    RETURN NEW;
END;
$$;
CREATE TRIGGER availability_plex_part_insert AFTER INSERT ON availability_releases
  FOR EACH ROW WHEN (NEW.id<>'')
  EXECUTE FUNCTION availability_plex_part_insert();
CREATE TRIGGER availability_plex_part_rekey AFTER UPDATE OF rating_key,id ON availability_releases
  FOR EACH ROW WHEN (NEW.id<>'' AND (NEW.rating_key<>OLD.rating_key OR NEW.id<>OLD.id))
  EXECUTE FUNCTION availability_plex_part_insert();`)
}
