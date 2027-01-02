package plex

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

type ownFoldersExperience struct {
	frontendtest.Experience
	asked *int
}

type ownFolderNames struct {
	core.Catalog
	asked *int
}

func (n ownFolderNames) LocalSourcesNamed(_ context.Context, sources []string, _ string) (map[string]bool, error) {
	*n.asked++
	return map[string]bool{sources[1]: true}, nil
}

func (e ownFoldersExperience) CatalogSource() core.Catalog { return ownFolderNames{asked: e.asked} }

func (ownFoldersExperience) LibraryBrowseFilter(_ context.Context, _ *core.User, id string, f core.Filter) (core.Filter, bool, error) {
	f.CatalogueSources = []string{"local:" + id}
	return f, true, nil
}

func (ownFoldersExperience) LibraryMembers(context.Context, core.LibraryID, []core.RatingKey) (map[core.RatingKey]bool, bool, error) {
	return nil, false, nil
}

// Every library of own files used to be searched by itself, each time through
// the matches of the whole catalogue. One question now tells which of them
// holds the name, and only those are read.
func TestSearchReadsOnlyTheOwnFoldersThatHoldTheName(t *testing.T) {
	asked := 0
	var read []string
	exp := ownFoldersExperience{asked: &asked, Experience: frontendtest.Experience{
		PublishedViewsFunc: func(context.Context) ([]frontend.View, error) {
			return []frontend.View{{ID: "11", LibraryID: 11, Name: "One", Native: plexBaseMovie}, {ID: "12", LibraryID: 12, Name: "Two", Native: plexBaseMovie}, {ID: "13", LibraryID: 13, Name: "Three", Native: plexBaseMovie}}, nil
		},
		LibraryItemsFunc: func(_ context.Context, _ *core.Viewer, _ core.Device, id string, _ frontend.ItemQuery) (core.Page, error) {
			read = append(read, id)
			return core.Page{Items: []core.Title{fightClub}, Total: 1}, nil
		},
	}}
	f := newFixture()
	t.Cleanup(func() { f.srv.Close() })
	f.srv.bindHost(frontend.Host{Experience: exp})
	items, sections, err := f.srv.searchLocalTitles(t.Context(), &Request{User: &ownerUser}, "fight club", 10)
	if err != nil {
		t.Fatal(err)
	}
	if asked != 1 || !slices.Equal(read, []string{"12"}) {
		t.Errorf("asked for the names %d times and read the libraries %v, want once and only 12", asked, read)
	}
	if len(items) != 1 || items[0].Key != fightClub.Key || sections[fightClub.Key].ID != 12 {
		t.Errorf("found %v in %v, want Fight Club in library 12", items, sections)
	}
}
