package pluginitems

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

// Of a library only few items have a rating a viewer with an age limit may see. The pages
// start from those, in every order, and are the pages of the whole list without the rest.
func TestFewRatedItemsAreFoundByTheirRating(t *testing.T) {
	ctx := t.Context()
	s, _ := openTestService(t, Options{DisableWriteChunkBudget: true})
	decl := plugins.MediaKindMeta{
		Key: "clip", Label: "Clips", Library: plugins.KindLibraryDecl{Name: "Clips"},
		Levels: []plugins.KindLevel{{Key: "clip", Label: "Clip", Playable: true}},
		Fields: []plugins.KindField{{Key: "contentRating", Type: "string", Label: "Rating", Indexed: true}},
		Browse: plugins.KindBrowseDecl{Sorts: []string{"title", "added", "released", "rating"}},
		Sync:   plugins.KindSyncDecl{Mode: plugins.KindSyncPull},
	}
	if _, err := s.UpsertKind(ctx, "community.clips", 43, decl, false); err != nil {
		t.Fatal(err)
	}
	var items []core.KindItem
	allowed := map[string]bool{}
	for i := range 60 {
		it := core.KindItem{ID: fmt.Sprintf("c%02d", i), Level: "clip", Title: fmt.Sprintf("Clip %02d", (i*7)%60), Playable: true, AddedAt: int64(1_700_000_000 + i%5), Rating: float64(i % 9)}
		rating := ""
		switch {
		case i%9 == 0:
			rating = "G"
		case i%10 == 0:
			rating = "R"
		}
		if rating != "" {
			it.Fields = map[string]json.RawMessage{"contentRating": rawJSON(t, rating)}
		}
		allowed[it.ID] = rating == "G"
		items = append(items, it)
	}
	if _, err := s.UpsertItems(ctx, "community.clips", "clip", items); err != nil {
		t.Fatal(err)
	}
	share := fewRatedShare
	t.Cleanup(func() { fewRatedShare = share })
	all := func(q BrowseQuery) (ids []string, total int) {
		t.Helper()
		for {
			page, err := s.Browse(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			for _, it := range page.Items {
				ids = append(ids, it.ID)
			}
			if total == 0 {
				total = page.Total
			}
			if page.NextCursor == "" {
				return ids, total
			}
			q.Cursor = page.NextCursor
		}
	}
	// The apps read a library in order; its own pages and rows don't.
	for _, ordered := range []bool{true, false} {
		for _, sort := range []string{"title:asc", "title:desc", "added:desc", "added:asc", "rating:desc"} {
			q := BrowseQuery{LibraryID: 43, Level: "clip", Sort: sort, Limit: 3, OrderedLibrary: ordered}
			want, _ := all(q)
			want = slices.DeleteFunc(want, func(id string) bool { return !allowed[id] })
			q.MaxContentRating = "PG"
			// 7 of 60: a share that isn't few, and one that is.
			fewRatedShare = 10
			if got, total := all(q); !slices.Equal(got, want) || total != len(want) || fromRated(t, s, q) {
				t.Errorf("ordered %t, by %s, not few: %v of %d, want %v, starts from the rated: %t", ordered, sort, got, total, want, fromRated(t, s, q))
			}
			fewRatedShare = 8
			got, total := all(q)
			if !slices.Equal(got, want) || total != len(want) || len(want) != 7 {
				t.Errorf("ordered %t, by %s: %v of %d, want %v", ordered, sort, got, total, want)
			}
			if !fromRated(t, s, q) {
				t.Errorf("ordered %t, by %s: the page doesn't start from the items with a rating", ordered, sort)
			}
		}
	}
}

// fromRated reports whether the first page starts from the items with a rating.
func fromRated(t *testing.T, s *Service, q BrowseQuery) bool {
	t.Helper()
	stats, seen := store.WithQueryStats(t.Context())
	if _, err := s.Browse(stats, q); err != nil {
		t.Fatal(err)
	}
	return slices.ContainsFunc(seen.Statements(), func(stmt store.StatementStat) bool {
		return strings.Contains(stmt.SQL, "ORDER BY") && strings.Contains(stmt.SQL, "_d.item_ref")
	})
}

// A track has its rating from its album or none, and an owner's rule can let titles without
// one in. With an age limit the page is the same, whether it starts from the rated ones.
func TestFewRatedItemsLeaveNothingOut(t *testing.T) {
	ctx := t.Context()
	s, _ := openTestService(t, Options{DisableWriteChunkBudget: true})
	decl := plugins.MediaKindMeta{
		Key: "music", Label: "Music", Library: plugins.KindLibraryDecl{Name: "Music"},
		Levels: []plugins.KindLevel{{Key: "album", Label: "Album"}, {Key: "track", Label: "Track", Playable: true}},
		Fields: []plugins.KindField{{Key: "contentRating", Type: "string", Label: "Rating", Indexed: true}, {Key: "genre", Type: "string", Label: "Genre", Indexed: true}},
		Browse: plugins.KindBrowseDecl{Sorts: []string{"title", "added"}},
		Sync:   plugins.KindSyncDecl{Mode: plugins.KindSyncPull},
	}
	if _, err := s.UpsertKind(ctx, "community.music", 44, decl, false); err != nil {
		t.Fatal(err)
	}
	var items []core.KindItem
	for album, rating := range []string{"G", "", "R", "PG"} {
		id := fmt.Sprintf("a%d", album)
		fields := map[string]json.RawMessage{"genre": rawJSON(t, "Pop")}
		if rating != "" {
			fields["contentRating"] = rawJSON(t, rating)
		}
		items = append(items, core.KindItem{ID: id, Level: "album", Title: "Album " + id, Fields: fields})
		for track, own := range []string{"", "G", "R"} {
			it := core.KindItem{ID: fmt.Sprintf("%st%d", id, track), Level: "track", ParentID: id, Title: fmt.Sprintf("Track %s %d", id, track), Playable: true}
			if own != "" {
				it.Fields = map[string]json.RawMessage{"contentRating": rawJSON(t, own)}
			}
			items = append(items, it)
		}
	}
	if _, err := s.UpsertItems(ctx, "community.music", "music", items); err != nil {
		t.Fatal(err)
	}
	unrated, err := libraryfilter.CompilePluginPolicy([]core.LibraryExclusion{{Action: "show", MediaType: "mixed", Match: "any", Rules: []core.CollectionRule{
		{Field: "contentRating", Op: "unknown"}, {Field: "genre", Op: "is", Value: json.RawMessage(`"Pop"`)}}}}, "hide", RuleFields(decl))
	if err != nil {
		t.Fatal(err)
	}
	few, share := fewRatedItems, fewRatedShare
	fewRatedShare = 1
	t.Cleanup(func() { fewRatedItems, fewRatedShare = few, share })
	for name, q := range map[string]BrowseQuery{
		"albums":                         {Level: "album"},
		"tracks, their own rating":       {Level: "track"},
		"every level":                    {AnyLevel: true},
		"two levels":                     {Levels: []string{"album", "track"}},
		"a rule that lets unrated in":    {AnyLevel: true, Policy: unrated},
		"a library that lets unrated in": {AnyLevel: true, TabPolicy: unrated},
		"the tracks of an unrated album": {ParentRef: core.NewItemRef("community.music", "music", "a1")},
	} {
		q.LibraryID, q.MaxContentRating, q.Sort, q.Limit = 44, "PG", "title:asc", 50
		q.OrderedLibrary = q.ParentRef == ""
		var pages [2][]string
		var totals [2]int
		for i, most := range []int{few, -1} {
			fewRatedItems = most
			page, err := s.Browse(ctx, q)
			if err != nil {
				t.Fatal(name, err)
			}
			totals[i] = page.Total
			for _, it := range page.Items {
				pages[i] = append(pages[i], it.ID)
			}
		}
		if !slices.Equal(pages[0], pages[1]) || totals[0] != totals[1] || len(pages[1]) == 0 {
			t.Errorf("%s: %v of %d, want %v of %d", name, pages[0], totals[0], pages[1], totals[1])
		}
	}
}
