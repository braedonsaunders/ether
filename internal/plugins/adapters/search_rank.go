package adapters

import (
	"context"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/pluginitems"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// StoredPluginSearchRanks supplies a stored FTS rank source plus the bounded
// live matches of a kind whose search does not expand people or containers.
func (c *KindCatalog) StoredPluginSearchRanks(ctx context.Context, lib core.Library, query string, q frontend.ItemQuery,
	viewer libraryfilter.PluginTitlePolicy) (core.StoredPluginSearchRank, []core.Title, bool, error) {
	if lib.Source == core.LibraryCollection || q.Sort != "" {
		return core.StoredPluginSearchRank{}, nil, false, nil
	}
	rec, err := c.kindForLibrary(ctx, lib)
	if err != nil {
		return core.StoredPluginSearchRank{}, nil, false, err
	}
	levels, matched := searchLevelsForQuery(rec.Decl, lib.Present, q)
	if !matched {
		return core.StoredPluginSearchRank{}, nil, true, nil
	}
	if slices.ContainsFunc(rec.Decl.Fields, func(field plugins.KindField) bool { return field.Type == "people" }) {
		return core.StoredPluginSearchRank{}, nil, false, nil
	}
	for _, level := range rec.Decl.Levels {
		if len(levels) != 0 && !slices.Contains(levels, level.Key) {
			continue
		}
		media, _ := pluginitems.ResolveMediaClassAndRole(level.Key, rec.Decl, lib.Present)
		if media == core.MediaClassMusic || rec.Decl.Browse.LiveSearch && rec.Decl.Browse.Expand.ExpandsLevel(level.Key) {
			return core.StoredPluginSearchRank{}, nil, false, nil
		}
	}

	ctx = core.WithExplicitSearch(ctx)
	policy, err := c.items.LibraryPolicy(ctx, lib)
	if err != nil {
		return core.StoredPluginSearchRank{}, nil, false, err
	}
	plan := pluginitems.SearchQuery{
		NoTotal: true, Query: strings.TrimSpace(query), Policy: policy, LibraryID: rec.LibraryID,
		ViewerID: core.CatalogViewerID(ctx), Levels: levels, Watched: q.Watched,
		Facets: mapFilterToFacets(rec.Decl, q.Filter), Limit: min(core.SearchProviderLimit, pluginitems.MaxBrowseLimit),
	}
	global := q.SearchView == ""
	rank, ok, err := c.items.StoredSearchRanks(ctx, plan, pluginTitleRankPolicy(rec, lib, q, viewer), q.Resumable, global)
	if err != nil || !ok || !rec.Decl.Browse.LiveSearch || c.mgr == nil {
		return rank, nil, ok, err
	}
	live := c.mergeLiveSearch(ctx, rec, plan, nil)
	projected, err := c.projectSearchHits(ctx, rec, lib, plan, q, live, 0, nil)
	if global {
		for i := range projected {
			projected[i].SearchScore = min(projected[i].SearchScore, 1) * 0.82
		}
	}
	return rank, projected, true, err
}
