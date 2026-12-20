package pluginitems

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend/compactids"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const component = "emby_plugin_facet_ids"
	store.RegisterAfter(component, "pluginitems", "frontend_compact_ids_emby_facet", "emby_catalog_facet_ids")
	var seedRefs, sqliteTriggers, postgresTriggers []string
	for _, facet := range []struct{ kind, fields string }{
		{"genre", "('genre','genres','tag','tags')"},
		{"musicgenre", "('genre','genres','tag','tags')"},
		{"studio", "('studio','studios')"},
		{"tag", "('tag','tags')"},
	} {
		prefix := "'" + facet.kind + ":'||"
		seedRefs = append(seedRefs, "SELECT "+prefix+"v_text AS ref FROM plugin_item_field_tally WHERE cnt>0 AND v_text<>'' AND field IN "+facet.fields)
		ref := prefix + "NEW.v_text"
		when := "NEW.cnt>0 AND NEW.v_text<>'' AND NEW.field IN " + facet.fields
		name := "emby_plugin_facet_" + facet.kind
		// The tally receives new vocabulary through inserts (including
		// UPSERT). Previously allocated IDs survive deletes and rebuilds.
		sqliteTriggers = append(sqliteTriggers, "CREATE TRIGGER "+name+" AFTER INSERT ON plugin_item_field_tally"+
			" FOR EACH ROW WHEN "+when+" AND NOT EXISTS (SELECT 1 FROM frontend_compact_ids"+
			" WHERE surface='emby' AND kind='facet-named' AND ref="+ref+") BEGIN\n"+
			compactids.AllocateSQL("emby", "facet-named", "SELECT "+ref+" AS ref")+"END;\n")
		postgresTriggers = append(postgresTriggers, "CREATE TRIGGER "+name+" AFTER INSERT ON plugin_item_field_tally"+
			" FOR EACH ROW WHEN ("+when+") EXECUTE FUNCTION emby_catalog_allocate_facet('"+facet.kind+"','v_text');\n")
	}
	seed := compactids.SeedSQL("emby", "facet-named", strings.Join(seedRefs, " UNION ALL "))
	store.Register(component, 1, seed+strings.Join(sqliteTriggers, ""))
	store.RegisterDialect(component, 1, store.Postgres, seed+strings.Join(postgresTriggers, ""))
}
