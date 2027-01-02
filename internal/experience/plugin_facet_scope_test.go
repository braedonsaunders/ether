package experience

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
)

type scopeLibraries struct {
	PluginLibraries
	known bool
}

func (scopeLibraries) RootMediaType(context.Context, core.Library) core.MediaType {
	return core.TypeMovie
}
func (l scopeLibraries) CompilePluginListing(context.Context, core.Library, frontend.ItemQuery, libraryfilter.PluginTitlePolicy) (ProjectedPluginPredicate, bool) {
	return ProjectedPluginPredicate{Where: "i.year>0", Complete: true}, l.known
}

type scopePolicy struct{ frontend.AccessPolicy }

func (scopePolicy) PluginTitleCataloguePolicy(*core.User) libraryfilter.PluginTitlePolicy {
	return libraryfilter.PluginTitlePolicy{}
}

// When it can't be told what is kept from a viewer, a filter has no values rather than all.
func TestPluginFacetScopeFailsClosed(t *testing.T) {
	broken := errors.New("the exclusions can't be read")
	lib := core.Library{ID: 7, Source: core.LibraryPlugin}
	for _, tc := range []struct {
		name  string
		known bool
		err   error
		ok    bool
	}{{"known", true, nil, true}, {"unread exclusions", true, broken, false}, {"unread kind", false, nil, false}} {
		s := &Service{}
		s.d.PluginLibraries = scopeLibraries{known: tc.known}
		s.d.Visibility.Policy = scopePolicy{}
		s.d.PageExclusions = func(context.Context, *core.User, core.MediaType) LibraryPageExclusions {
			return LibraryPageExclusions{Err: tc.err}
		}
		ctx, err := s.pluginFacetScope(t.Context(), &core.User{ID: 1}, lib)
		if (err == nil) != tc.ok || tc.ok != (PluginProjectedPredicate(ctx, lib.ID).Where != "") {
			t.Errorf("%s: %v, %+v", tc.name, err, PluginProjectedPredicate(ctx, lib.ID))
		}
	}
}
