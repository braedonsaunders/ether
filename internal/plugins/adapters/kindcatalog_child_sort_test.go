package adapters

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/pluginitems"
	"github.com/braedonsaunders/ether/internal/plugins"
)

func TestCustomContainerChildrenDefaultToTitleSort(t *testing.T) {
	rec := pluginitems.KindRecord{Decl: plugins.MediaKindMeta{
		Browse: plugins.KindBrowseDecl{Sorts: []string{"title", "rating"}},
	}}
	lib := core.Library{}
	if got := childBrowseSort(rec, lib, frontend.ItemQuery{}, core.MediaRole("country")); got != "title:asc" {
		t.Fatalf("custom role child sort = %q, want title:asc", got)
	}
	// Structural hierarchy roles keep authored index order (episodes, seasons, albums).
	if got := childBrowseSort(rec, lib, frontend.ItemQuery{}, core.MediaRoleEpisode); got != "index:asc" {
		t.Fatalf("episode child sort = %q, want index:asc", got)
	}
	// A custom role whose kind does not prefer title order keeps index order.
	ratingFirst := pluginitems.KindRecord{Decl: plugins.MediaKindMeta{
		Browse: plugins.KindBrowseDecl{Sorts: []string{"rating", "title"}},
	}}
	if got := childBrowseSort(ratingFirst, lib, frontend.ItemQuery{}, core.MediaRole("country")); got != "index:asc" {
		t.Fatalf("rating-first custom role child sort = %q, want index:asc", got)
	}
}
