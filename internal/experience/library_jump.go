package experience

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

var _ frontend.LibraryJumpCounter = (*Service)(nil)

// LibraryJumpCounts implements frontend.LibraryJumpCounter. It reads the
// catalogue's maintained first-character tally once, for a whole catalogue
// library the viewer sees without restriction. Every other library, and a
// tally that cannot answer within its budget, reports ok false at once:
// such a count would read the library's members or titles.
func (s *Service) LibraryJumpCounts(ctx context.Context, viewer *core.Viewer, viewID string) ([]core.FacetValue, bool, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	f, ok, err := s.libraryJumpFilter(ctx, viewer, viewID)
	if err != nil || !ok {
		return nil, false, err
	}
	// Tally-only reads never count the library or start a recount;
	// local only never syncs a source.
	ctx = frontend.WithLibraryJumpRead(ctx)
	vals, err := s.d.FacetFilter(ctx, f, "firstCharacter")
	if err != nil || len(vals) == 0 {
		return nil, false, err
	}
	return vals, true, nil
}

// LibraryJumpScope implements frontend.LibraryJumpCounter with the same
// checks LibraryJumpCounts makes before its read.
func (s *Service) LibraryJumpScope(ctx context.Context, viewer *core.Viewer, viewID string) (bool, error) {
	_, ok, err := s.libraryJumpFilter(core.WithCatalogViewer(ctx, viewer), viewer, viewID)
	return ok, err
}

// libraryJumpFilter is the catalogue filter of a whole catalogue library
// the viewer sees without restriction. ok is false for any other library
// or viewer: plugin, owned, collection, list-sourced and rule-restricted
// libraries, and viewers with a rating limit, viewer rules, share limits
// or household exclusions. It reads no titles or members.
func (s *Service) libraryJumpFilter(ctx context.Context, viewer *core.Viewer, viewID string) (core.Filter, bool, error) {
	if s.d.FacetFilter == nil || s.d.PageExclusions == nil {
		return core.Filter{}, false, nil
	}
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return core.Filter{}, false, err
	}
	if v.MaxContentRating != "" {
		return core.Filter{}, false, nil
	}
	if s.d.ViewerRules != nil {
		if _, judged := s.d.ViewerRules(v); judged {
			return core.Filter{}, false, nil
		}
	}
	lib, mt, err := s.browseLibraryScope(ctx, v, viewID)
	if err != nil {
		return core.Filter{}, false, err
	}
	if lib.IsPluginBacked() || (lib.Source != core.LibraryBuiltin && lib.Source != core.LibraryCatalog) || lib.ArrBacked() || libraryIsRuleSubset(lib) {
		return core.Filter{}, false, nil
	}
	f, err := s.indexedLibraryFilter(ctx, v, lib, mt)
	if err != nil {
		if errors.Is(err, core.ErrNotAvailable) {
			return core.Filter{}, false, nil
		}
		return core.Filter{}, false, err
	}
	// The tally corrects for bounded per-title exclusions such as hidden recording copies.
	if len(f.ExtraRules) > 0 || f.IncludeKeys != nil || f.Group != nil || len(f.ExcludeGenres) > 0 || len(f.ExcludeKeywords) > 0 ||
		f.MaxContentRating != "" || f.MinContentRating != "" || len(f.ContentRatings) > 0 || len(f.ExcludeContentRatings) > 0 ||
		len(f.IncludeCollectionNames) > 0 || len(f.ExcludeCollectionNames) > 0 || len(f.CatalogueSources) > 0 {
		return core.Filter{}, false, nil
	}
	return f, true, nil
}

// pluginJumpCounter is the plugin adapter surface used for jump counts.
type pluginJumpCounter interface {
	PluginJumpCounts(context.Context, core.Library, frontend.ItemQuery) ([]core.FacetValue, bool, error)
}

// pluginLibraryJumpScope resolves a plugin library view and the scoped
// context its jump counts and bucket-started listings share. ok is false for
// every other library or viewer: collections, restricted viewers, tab
// filters and viewers whose plugin rules cannot be applied to indexed counts.
func (s *Service) pluginLibraryJumpScope(ctx context.Context, viewer *core.Viewer, viewID string, q frontend.ItemQuery) (core.Library, pluginJumpCounter, context.Context, bool, error) {
	if s.d.PluginLibraries == nil {
		return core.Library{}, nil, ctx, false, nil
	}
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return core.Library{}, nil, ctx, false, err
	}
	if v.MaxContentRating != "" || q.Filter.TabRules != nil || q.Filter.TabFallback != "" || s.pluginTitlesHidden(v) || ViewerRestricted(s.d.Visibility.Policy, v) {
		return core.Library{}, nil, ctx, false, nil
	}
	if s.d.ViewerRules != nil {
		if _, judged := s.d.ViewerRules(v); judged {
			return core.Library{}, nil, ctx, false, nil
		}
	}
	lib, _, err := s.browseLibraryScope(ctx, v, viewID)
	if err != nil || !lib.IsPluginBacked() || lib.Source != core.LibraryPlugin {
		return core.Library{}, nil, ctx, false, err
	}
	reader, ok := s.d.PluginLibraries.(pluginJumpCounter)
	if !ok {
		return core.Library{}, nil, ctx, false, nil
	}
	scoped, ok, err := s.pluginViewerPredicate(ctx, v, lib, q)
	if err != nil {
		return core.Library{}, nil, ctx, false, err
	}
	if ok {
		ctx = scoped
	} else {
		ctx = s.pluginProjectedBrowseContext(ctx, v, lib, q)
		if PluginProjectedPredicate(ctx, lib.ID).Where == "" && !s.pluginPolicyPassiveFor(ctx, v, lib, q, true) {
			return core.Library{}, nil, ctx, false, nil
		}
	}
	return lib, reader, ctx, true, nil
}

// PluginLibraryJumpCounts implements frontend.PluginLibraryJumpCounter for a
// plugin library view. Counts use the same level, discovery scope and viewer
// policy as the title-ascending listing.
func (s *Service) PluginLibraryJumpCounts(ctx context.Context, viewer *core.Viewer, viewID string, q frontend.ItemQuery) ([]core.FacetValue, bool, error) {
	lib, reader, scoped, ok, err := s.pluginLibraryJumpScope(ctx, viewer, viewID, q)
	if err != nil || !ok {
		return nil, false, err
	}
	return reader.PluginJumpCounts(scoped, lib, q)
}

// PluginLibraryJumpScope implements frontend.PluginLibraryJumpCounter with
// the same checks PluginLibraryJumpCounts makes before its read.
func (s *Service) PluginLibraryJumpScope(ctx context.Context, viewer *core.Viewer, viewID string, q frontend.ItemQuery) (bool, error) {
	_, _, _, ok, err := s.pluginLibraryJumpScope(ctx, viewer, viewID, q)
	return ok, err
}
