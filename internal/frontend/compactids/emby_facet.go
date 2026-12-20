package compactids

import "github.com/braedonsaunders/ether/internal/store"

func init() {
	// Catalog and plugin item triggers share the PostgreSQL allocator.
	const component = "frontend_compact_ids_emby_facet"
	store.RegisterAfter(component, "frontend_compact_ids")
	store.Register(component, 1, "")
	store.RegisterDialect(component, 1, store.Postgres, `
CREATE OR REPLACE FUNCTION emby_catalog_allocate_facet() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE reference TEXT; allocated BIGINT;
BEGIN
 reference := TG_ARGV[0] || ':' || (to_jsonb(NEW)->>TG_ARGV[1]);
 IF EXISTS (SELECT 1 FROM frontend_compact_ids
  WHERE surface='emby' AND kind='facet-named' AND ref=reference) THEN RETURN NULL; END IF;
 UPDATE frontend_compact_id_counters SET last_id=last_id WHERE surface='emby' AND kind='facet-named';
 IF NOT EXISTS (SELECT 1 FROM frontend_compact_ids
  WHERE surface='emby' AND kind='facet-named' AND ref=reference) THEN
  UPDATE frontend_compact_id_counters SET last_id=last_id+1
  WHERE surface='emby' AND kind='facet-named' AND last_id<2147483647 RETURNING last_id INTO allocated;
  IF NOT FOUND THEN RAISE EXCEPTION 'Emby facet identity namespace exhausted'; END IF;
  INSERT INTO frontend_compact_ids(surface,kind,ref,id) VALUES('emby','facet-named',reference,allocated);
 END IF;
 RETURN NULL;
END $$;
`)
}
