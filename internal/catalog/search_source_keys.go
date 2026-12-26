package catalog

import "github.com/braedonsaunders/ether/internal/store"

func init() {
	// The title publisher already writes the canonical title key. The views expose
	// that key to search without copying the catalogue.
	const component = "catalog_search_source_keys"
	store.RegisterAfter(component, "catalog")
	store.Register(component, 1, `
CREATE VIEW catalog_search_titles AS
	SELECT t.*, t.key AS canonical_key FROM catalog_titles t;
`+searchCreditsView)
}
