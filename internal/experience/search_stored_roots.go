package experience

import (
	"context"
	"reflect"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s *Service) searchStoredRoots(ctx context.Context, v *core.User, query string, types []core.MediaType, scope core.Library, q frontend.ItemQuery, unified bool) (frontend.SearchPage, bool, bool, error) {
	if s.d.StoredRootSearchPage == nil || s.d.PageExclusions == nil || s.d.Search.Natural != nil ||
		unified || len(types) == 0 || q.Sort != "" || q.Level != "" || q.Role != "" || q.Season != nil ||
		q.FilterByProviderIDs || q.Filter.Group != nil || q.StartAt != 0 || q.AdjacentTo != 0 ||
		!reflect.DeepEqual(q.Filter, core.Filter{}) {
		return frontend.SearchPage{}, false, false, nil
	}
	for _, typ := range types {
		if typ != core.TypeMovie && typ != core.TypeShow {
			return frontend.SearchPage{}, false, false, nil
		}
	}
	var libs []core.Library
	switch {
	case q.SearchView != "":
		libs = []core.Library{scope}
	case s.d.PluginLibraries != nil:
		var err error
		libs, err = s.d.PluginLibraries.Libraries(ctx)
		if err != nil {
			return frontend.SearchPage{}, false, false, err
		}
	default:
		for _, lib := range s.libraries() {
			libs = append(libs, core.Library{ID: core.LibraryID(lib.ID), MediaType: lib.Type, Source: core.LibraryBuiltin})
		}
	}
	var filters []core.Filter
	exclusions := make(map[core.MediaType]LibraryPageExclusions, len(types))
	for _, lib := range libs {
		if !v.AllowsLibrary(lib.ID) {
			continue
		}
		media, _, published := s.publishedLibrary(ctx, lib)
		if !published {
			continue
		}
		if lib.IsPluginBacked() {
			if !q.CatalogueOnly && s.PluginInGlobalSearch(ctx, lib.PluginID) {
				return frontend.SearchPage{}, false, false, nil
			}
			continue
		}
		// Owned libraries also contribute local-name membership. Their key
		// source must be combined with the lexicon before using this reader.
		if lib.ArrBacked() || lib.FolderOnly() || lib.RulesBroken {
			return frontend.SearchPage{}, false, false, nil
		}
		if lib.Source == core.LibraryCollection && lib.CollectionID <= 0 {
			continue
		}
		for _, typ := range types {
			if media != "" && typ != media {
				continue
			}
			ex, ok := exclusions[typ]
			if !ok {
				ex = s.d.PageExclusions(ctx, v, typ)
				if ex.Err != nil {
					return frontend.SearchPage{}, false, false, ex.Err
				}
				exclusions[typ] = ex
			}
			if !ex.AvailabilityInSQL {
				return frontend.SearchPage{}, false, false, nil
			}
			base := s.libraryBrowseFilter(ctx, v, lib, q.Filter)
			if core.IsBuiltinLibrary(lib.ID) && q.SearchView == "" {
				base.ExtraRules = nil
			}
			base.Type = typ
			filter, none := applyViewerBrowseFilter(base, v, ex, typ)
			if none {
				continue
			}
			filter, fits, none, err := s.userStateFilter(ctx, v, filter, q)
			if err != nil || !fits {
				return frontend.SearchPage{}, false, false, err
			}
			if !none {
				filters = append(filters, filter)
			}
		}
	}
	if len(filters) == 0 {
		return frontend.SearchPage{}, false, false, nil
	}

	limit := q.Limit
	if q.CountOnly {
		limit = 0
	}
	ctx = s.d.Search.withViewer(ctx, v)
	page, ok, err := s.d.StoredRootSearchPage(ctx, query, types, filters, max(0, q.Offset), limit)
	if err != nil || !ok || page.Total == 0 {
		return frontend.SearchPage{}, false, false, err
	}
	if len(page.Items) > 0 {
		allowed, err := s.visibleCandidates(ctx, v, page.Items)
		if err != nil || len(allowed) != len(page.Items) {
			return frontend.SearchPage{}, false, false, err
		}
	}
	return canonicalSearchWindowPage(page, q, false), namesTitle(query, page.Items), true, nil
}
