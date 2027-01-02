package pluginitems

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/sharefilter/ratingcases"
)

// A plugin library follows the catalogue's rule: a page in SQL and one item in
// Go say the same about every rating, and what ratingcases says is right.
func TestPluginItemsFollowTheRatingRule(t *testing.T) {
	ctx := t.Context()
	items, db := openTestService(t, Options{DisableWriteChunkBudget: true})
	c, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	policy, err := safety.New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	const pluginID = "community.ratings"
	const libraryID core.LibraryID = 45
	decl := plugins.MediaKindMeta{
		Key: "film", Label: "Films", Library: plugins.KindLibraryDecl{Name: "Films"},
		Levels: []plugins.KindLevel{{Key: "film", Label: "Film", Playable: true}},
		Fields: []plugins.KindField{{Key: "contentRating", Type: "string", Label: "Rating"}, {Key: "mpaa", Type: "string", Label: "MPAA"}},
		Sync:   plugins.KindSyncDecl{Mode: plugins.KindSyncPull},
	}
	if _, err := items.UpsertKind(ctx, pluginID, libraryID, decl, false); err != nil {
		t.Fatal(err)
	}
	ratings := ratingcases.Stored()
	var films []core.KindItem
	for i, rating := range ratings {
		field := []string{"contentRating", "mpaa"}[i%2]
		films = append(films, core.KindItem{ID: fmt.Sprint(i), Level: "film", Title: fmt.Sprintf("Film %04d", i), Fields: map[string]json.RawMessage{field: rawJSON(t, rating)}})
	}
	for start := 0; start < len(films); start += 500 {
		if _, err := items.UpsertItems(ctx, pluginID, decl.Key, films[start:min(start+500, len(films))]); err != nil {
			t.Fatal(err)
		}
	}
	keys := map[core.RatingKey]int{}
	for i := range films {
		ref := core.NewItemRef(pluginID, decl.Key, films[i].ID)
		rows, err := items.GetByRefs(ctx, []core.ItemRef{ref})
		if err != nil {
			t.Fatal(err)
		}
		keys[rows[ref].Item.Key] = i
	}
	viewer := &core.User{ID: 9}
	check := func(spec, not string) {
		t.Helper()
		policy.SetPlexShare(func(*core.User) safety.PlexShare { return safety.PlexShare{FilterMovies: spec} })
		rank, err := items.TitleBrowseRank(ctx, BrowseQuery{LibraryID: libraryID, Level: "film"}, core.SortTitle, nil, false, TitleRankPolicy{
			Viewer: libraryfilter.PluginTitlePolicy{Movie: policy.BrowseShareFilter(viewer, core.TypeMovie)}, Decl: decl, LevelTypes: map[core.MediaType][]string{core.TypeMovie: {"film"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		page, err := c.BrowseTitleUnion(ctx, core.BrowseQuery{Sort: core.SortTitle, Limit: len(films)}, nil, rank)
		if err != nil {
			t.Fatal(err)
		}
		shown := map[int]bool{}
		for _, item := range page.Items {
			shown[keys[item.Key]] = true
		}
		wrong := 0
		for i, rating := range ratings {
			title := Project(films[i], decl, core.Presentations{})
			want := policy.Allowed(viewer, &title)
			if not != "" && want != (!ratingcases.LeftOut(not, rating) && title.ContentRating != contentrating.UncertifiedAdult) {
				t.Errorf("%s: Go shows %q %t", spec, rating, want)
			}
			if shown[i] != want {
				if wrong++; wrong <= 5 {
					t.Errorf("%s: SQL shows %q %t, Go %t", spec, rating, shown[i], want)
				}
			}
		}
		if wrong > 5 {
			t.Errorf("%s: %d ratings differ", spec, wrong)
		}
	}
	for _, value := range ratingcases.Values {
		check("contentRating!="+value, value)
		check("contentRating="+value, "")
	}
	for _, list := range ratingcases.Lists {
		check("contentRating!="+list, "")
		check("contentRating="+list, "")
	}
}
