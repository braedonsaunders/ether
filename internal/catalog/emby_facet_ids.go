package catalog

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend/compactids"
	"github.com/braedonsaunders/ether/internal/store"
)

// Allocate stable Emby numbers as catalogue facts are published. Keeping the
// existing namespace preserves IDs already saved by clients.
func init() {
	const component = "emby_catalog_facet_ids"
	const kind = "facet-named"
	store.RegisterAfter(component, "catalog", "frontend_compact_ids_emby_facet")
	facets := []struct {
		table, column, kind string
		version             int
	}{
		{"catalog_genres", "genre", "genre", 1},
		{"catalog_genres", "genre", "musicgenre", 2},
		{"catalog_studios", "studio", "studio", 1},
		{"catalog_keywords", "keyword", "tag", 1},
	}
	for version := 1; version <= 2; version++ {
		var refs, sqliteTriggers, postgresTriggers []string
		for _, facet := range facets {
			if facet.version != version {
				continue
			}
			prefix := "'" + facet.kind + ":'||"
			refs = append(refs, "SELECT "+prefix+facet.column+" AS ref FROM "+facet.table+" WHERE "+facet.column+"<>''")
			// Facts are normally replaced by INSERT. UPDATE is also supported
			// for direct catalogue corrections.
			for _, event := range []string{"INSERT", "UPDATE OF " + facet.column} {
				name := "emby_facet_" + facet.kind + "_" + strings.ToLower(strings.Fields(event)[0])
				ref := prefix + "NEW." + facet.column
				sqliteTriggers = append(sqliteTriggers, "CREATE TRIGGER "+name+" AFTER "+event+" ON "+facet.table+
					" FOR EACH ROW WHEN NEW."+facet.column+"<>'' AND NOT EXISTS (SELECT 1 FROM frontend_compact_ids WHERE surface='emby' AND kind='facet-named' AND ref="+ref+") BEGIN\n"+
					compactids.AllocateSQL("emby", kind, "SELECT "+ref+" AS ref")+"END;\n")
				postgresTriggers = append(postgresTriggers, "CREATE TRIGGER "+name+" AFTER "+event+" ON "+facet.table+
					" FOR EACH ROW WHEN (NEW."+facet.column+"<>'') EXECUTE FUNCTION emby_catalog_allocate_facet('"+facet.kind+"','"+facet.column+"');\n")
			}
		}
		seed := compactids.SeedSQL("emby", kind, strings.Join(refs, " UNION ALL "))
		store.Register(component, version, seed+strings.Join(sqliteTriggers, ""))
		store.RegisterDialect(component, version, store.Postgres, seed+strings.Join(postgresTriggers, ""))
	}
}
