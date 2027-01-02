package catalog

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/store"
)

func ownFolderRules() []core.LibraryExclusion {
	return []core.LibraryExclusion{
		{Action: "show", Match: "all", Rules: []core.CollectionRule{{Field: "ownFolders", Op: "is", Value: []byte("true")}}},
		{Action: "hide", Scope: core.VisibilityDiscovery, Match: "all", Rules: []core.CollectionRule{{Field: "votes", Op: "lte", Value: []byte("249")}}},
	}
}

func TestOwnFolderRule(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	libs, err := libraries.New(ctx, db, libraries.Options{})
	check(err)
	lm, err := localmedia.New(db, localmedia.Options{})
	check(err)
	defer lm.Close()
	rules := ownFolderRules()
	c, err := New(db, nil, config.Catalog{}, nil, WithLibraryPolicies(LibraryPolicies{MovieRules: rules, ShowRules: rules}))
	check(err)
	defer c.Close()
	for _, tc := range []struct {
		id   core.LibraryID
		typ  core.MediaType
		key  core.RatingKey
		kind string
	}{
		{core.LibraryMovies, core.TypeMovie, core.MovieKey(42), "movie"},
		{core.LibraryShows, core.TypeShow, core.ShowKey(42), "episode"},
	} {
		check(libs.SetRules(ctx, tc.id, rules, "show"))
		root, err := lm.CreateRoot(ctx, tc.id, t.TempDir())
		check(err)
		title := core.Title{Key: tc.key, Type: tc.typ, Title: "Quiet harbour", Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}
		check(c.upsert(ctx, title, upsertOpts{browsable: true}))
		f := core.Filter{Type: tc.typ}
		verify := func(want int, searchable bool) {
			t.Helper()
			page, err := c.Browse(ctx, core.BrowseQuery{Filter: f, Limit: 10, Sort: core.SortTitle})
			check(err)
			count, err := c.CountLibraryBrowse(ctx, f)
			check(err)
			home := c.DiscoveryVisibleForViewerContext(ctx, nil, &title)
			hits, err := c.Search(core.WithExplicitSearch(ctx), title.Title, []core.MediaType{tc.typ}, 10)
			check(err)
			search := len(hits) == 1 && hits[0].Key == tc.key
			if len(page.Items) != want || page.Total != want || count != want || home != (want == 1) || search != searchable || c.SearchVisibleInScope(ctx, &title) != searchable {
				t.Fatalf("%s want %d, page %d total %d count %d home %v search %v", tc.typ, want, len(page.Items), page.Total, count, home, search)
			}
		}
		// A matching title in another library does not belong to this one.
		_, err = db.ExecContext(ctx, "INSERT INTO libraries_catalogue_members(source_id,key) VALUES(?,?)", core.LocalCatalogueSource(37), tc.key)
		check(err)
		source := core.LocalCatalogueSource(tc.id)
		verify(0, true)
		entry := localmedia.Entry{RelPath: "Quiet harbour.mkv", Kind: localmedia.KindVideo, Size: 1024, ModTime: title.Released}
		check(lm.ApplyChanges(ctx, root.ID, []localmedia.Change{{Op: localmedia.OpAdded, Entry: entry}}))
		proposal := localmedia.Proposal{RelPath: entry.RelPath, Kind: tc.kind, Confidence: 0.99, Source: "parse+search", Candidates: []localmedia.Candidate{{TMDB: 42, Kind: tc.kind, Title: title.Title, Score: 0.99}}}
		if tc.kind == "episode" {
			proposal.Season = 1
			proposal.Episodes = []int{1}
		}
		check(lm.ApplyProposals(ctx, root.ID, []localmedia.Proposal{proposal}))
		check(c.RefreshLibraryMembership(ctx, source))
		verify(1, true)
		// An everywhere hide also applies to a saved key, even though
		// the viewer could otherwise open the local copy.
		hide := ownFolderRules()[:1]
		hide[0].Action = "hide"
		check(c.SetLibraryPolicies(ctx, LibraryPolicies{MovieRules: hide, ShowRules: hide}))
		verify(0, false)
		viewer := &core.User{ID: 23}
		detail, play := c.VisibleForViewerContext(ctx, viewer, &title), c.RulesAllow(ctx, viewer, &title)
		if detail || play {
			t.Fatalf("%s hidden local title still available by key: detail=%v play=%v", tc.typ, detail, play)
		}
		// A negative condition in an everywhere rule must also govern search.
		negative := []core.LibraryExclusion{{Action: "hide", Match: "all", Rules: []core.CollectionRule{{Field: "ownFolders", Op: "is", Value: []byte("false")}}}}
		check(c.SetLibraryPolicies(ctx, LibraryPolicies{MovieRules: negative, ShowRules: negative}))
		verify(1, true)
		files, err := lm.ListFilesInDir(ctx, root.ID, "")
		check(err)
		if len(files) != 1 {
			t.Fatal(len(files))
		}
		check(lm.Unmatch(ctx, files[0].ID))
		check(c.RefreshLibraryMembership(ctx, source))
		verify(0, false)
		check(c.SetLibraryPolicies(ctx, LibraryPolicies{MovieRules: rules, ShowRules: rules}))
		verify(0, true)
	}
}
