package admin

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/catalog"
)

// The app wires Deps.CatalogTags to the catalog; the tag routes answered 503
// while they looked only at CatalogHelper (the collections service).
var (
	_ catalogTagger     = (*catalog.Catalog)(nil)
	_ catalogTagLister  = (*catalog.Catalog)(nil)
	_ catalogBulkTagger = (*catalog.Catalog)(nil)
)

func TestCatalogTagsPrefersItsOwnDependency(t *testing.T) {
	tags, helper := &catalog.Catalog{}, struct{ CatalogHelper }{}
	if got := (&Handler{deps: Deps{CatalogTags: tags, CatalogHelper: helper}}).catalogTags(); got != any(tags) {
		t.Fatalf("catalogTags = %T, want the catalog", got)
	}
	if got := (&Handler{deps: Deps{CatalogHelper: helper}}).catalogTags(); got != any(helper) {
		t.Fatalf("catalogTags without CatalogTags = %T, want CatalogHelper", got)
	}
}
