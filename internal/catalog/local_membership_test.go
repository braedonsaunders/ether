package catalog

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	_ "github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestLocalFoldersCatalogueMembership(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	c, err := New(db, nil, config.Catalog{ReleaseMode: config.ModeDigital}, nil)
	if err != nil {
		t.Fatal(err)
	}

	var changed atomic.Int32
	lm, err := localmedia.New(db, localmedia.Options{
		OnMembershipChanged: func(core.LibraryID) {
			changed.Add(1)
			c.CatalogueSourcesChanged()
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	future := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	matchedMovie, otherMovie := core.MovieKey(101), core.MovieKey(102)
	show := core.ShowKey(201)
	season1, season2 := core.SeasonKey(201, 1), core.SeasonKey(201, 2)
	ep1, ep2 := core.EpisodeKey(201, 1, 1), core.EpisodeKey(201, 2, 1)
	for _, title := range []core.Title{
		{Key: matchedMovie, Type: core.TypeMovie, Title: "Local Movie", Released: future, Year: 2024},
		{Key: otherMovie, Type: core.TypeMovie, Title: "Remote Movie", Released: future, Year: 2024},
		{Key: show, Type: core.TypeShow, Title: "Local Show", Released: future, Year: 2023},
		{Key: season1, Type: core.TypeSeason, ShowKey: show, Season: 1, Title: "Season 1", Released: future},
		{Key: season2, Type: core.TypeSeason, ShowKey: show, Season: 2, Title: "Season 2", Released: future},
		{Key: ep1, Type: core.TypeEpisode, ShowKey: show, Season: 1, Episode: 1, Title: "Pilot", Released: future},
		{Key: ep2, Type: core.TypeEpisode, ShowKey: show, Season: 2, Episode: 1, Title: "Premiere", Released: future},
	} {
		if err := c.UpsertTitle(ctx, title, false); err != nil {
			t.Fatal(err)
		}
	}

	const libID = core.LibraryID(7)
	if _, err := db.ExecContext(ctx,
		`INSERT INTO libraries(id, key, name, source, media_type, created_at, updated_at)
		 VALUES(?, 'home-media', 'Home Media', 'local-folders', '', 1, 1)`,
		int64(libID)); err != nil {
		t.Fatal(err)
	}

	rootDir := t.TempDir()
	root, err := lm.CreateRoot(ctx, libID, rootDir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_700_000_000, 0).UTC()
	changes := []localmedia.Change{
		{Op: localmedia.OpAdded, Entry: localmedia.Entry{RelPath: "Movies/Local Movie (2024).mkv", Size: 1024, ModTime: now, Kind: localmedia.KindVideo}},
		{Op: localmedia.OpAdded, Entry: localmedia.Entry{RelPath: "TV/Local Show/S02E01.mkv", Size: 2048, ModTime: now, Kind: localmedia.KindVideo}},
		{Op: localmedia.OpAdded, Entry: localmedia.Entry{RelPath: "Family/2019/Birthday.mp4", Size: 512, ModTime: now, Kind: localmedia.KindVideo}},
	}
	if err := lm.ApplyChanges(ctx, root.ID, changes); err != nil {
		t.Fatal(err)
	}
	proposals := []localmedia.Proposal{
		{
			RelPath:    "Movies/Local Movie (2024).mkv",
			Kind:       "movie",
			Candidates: []localmedia.Candidate{{TMDB: 101, Kind: "movie", Title: "Local Movie", Year: 2024, Score: 0.99}},
			Confidence: 0.99,
			Source:     "parse+search",
		},
		{
			RelPath:    "TV/Local Show/S02E01.mkv",
			Kind:       "episode",
			Candidates: []localmedia.Candidate{{TMDB: 201, Kind: "episode", Title: "Local Show", Year: 2023, Score: 0.99}},
			Confidence: 0.99,
			Source:     "parse+search",
			Season:     2,
			Episodes:   []int{1},
		},
		{
			RelPath:      "Family/2019/Birthday.mp4",
			Kind:         "personal",
			Source:       "personal",
			PersonalPath: []string{"Family", "2019"},
		},
	}
	if err := lm.ApplyProposals(ctx, root.ID, proposals); err != nil {
		t.Fatal(err)
	}
	if changed.Load() == 0 {
		t.Fatalf("expected OnMembershipChanged callback after ApplyProposals")
	}

	source := core.LocalCatalogueSource(libID)
	for _, tc := range []struct {
		kind core.MediaType
		keys []core.RatingKey
	}{
		{core.TypeSeason, []core.RatingKey{season1, season2}},
		{core.TypeEpisode, []core.RatingKey{ep1, ep2}},
	} {
		members, err := c.TitlesInFilter(ctx, core.Filter{Type: tc.kind, CatalogueSources: []string{source}}, tc.keys)
		if err != nil || len(members) != 1 || !members[tc.keys[1]] {
			t.Fatalf("%s direct membership: %+v, err=%v", tc.kind, members, err)
		}
	}
	for _, tc := range []struct {
		name string
		kind core.MediaType
		want []core.RatingKey
	}{
		{"movie", core.TypeMovie, []core.RatingKey{matchedMovie}},
		{"show", core.TypeShow, []core.RatingKey{show}},
		{"season", core.TypeSeason, []core.RatingKey{season2}},
		{"episode", core.TypeEpisode, []core.RatingKey{ep2}},
		{"mixed", "", []core.RatingKey{matchedMovie, show}},
	} {
		f := core.Filter{
			Type:              tc.kind,
			CatalogueSources:  []string{source},
			GatePolicy:        "no evidence",
			MovieGateCutoff:   1,
			ShowGateCutoff:    1,
			EpisodeGateCutoff: 1,
		}
		page, err := c.Browse(ctx, core.BrowseQuery{Filter: f, Sort: core.SortKey, Limit: 10})
		if err != nil {
			t.Fatalf("%s browse: %v", tc.name, err)
		}
		if page.Total != len(tc.want) || len(page.Items) != len(tc.want) {
			t.Fatalf("%s browse: got total=%d len=%d, want %d (%+v)", tc.name, page.Total, len(page.Items), len(tc.want), page.Items)
		}
		for i, k := range tc.want {
			if page.Items[i].Key != k {
				t.Fatalf("%s browse[%d]: got %v, want %v", tc.name, i, page.Items[i].Key, k)
			}
		}
	}

	// ArrChildren / CountStoredEpisodes / ArrLibraryDownloaded / VisibleForViewerContext
	seasons, err := c.ArrChildren(ctx, core.Title{Key: show, Type: core.TypeShow}, false, []string{source})
	if err != nil || len(seasons) != 1 || seasons[0].Key != season2 {
		t.Fatalf("ArrChildren seasons: %+v err=%v", seasons, err)
	}
	eps, err := c.ArrChildren(ctx, core.Title{Key: season2, Type: core.TypeSeason, ShowKey: show, Season: 2}, false, []string{source})
	if err != nil || len(eps) != 1 || eps[0].Key != ep2 {
		t.Fatalf("ArrChildren episodes: %+v err=%v", eps, err)
	}
	if !c.ArrLibraryDownloaded(ctx, matchedMovie) || !c.ArrLibraryDownloaded(ctx, ep2) || c.ArrLibraryDownloaded(ctx, ep1) || c.ArrLibraryDownloaded(ctx, otherMovie) {
		t.Fatalf("ArrLibraryDownloaded mismatch")
	}

	movieTitle, err := c.Get(ctx, matchedMovie)
	if err != nil || !c.VisibleForViewerContext(ctx, nil, movieTitle) {
		t.Fatalf("expected matched local movie visible in ModeDigital: title=%+v err=%v", movieTitle, err)
	}
	allowedViewer := &core.User{ID: 99, AllowedLibraries: []core.LibraryID{libID}}
	deniedViewer := &core.User{ID: 99, AllowedLibraries: []core.LibraryID{999}}
	if !c.VisibleForViewerContext(ctx, allowedViewer, movieTitle) {
		t.Fatalf("expected allowed viewer to see matched local movie")
	}
	if c.VisibleForViewerContext(ctx, deniedViewer, movieTitle) {
		t.Fatalf("expected viewer without local library access not to see future unreleased movie")
	}

	if err := c.RefreshLibraryMembership(ctx, source); err != nil {
		t.Fatal(err)
	}
	_, _, matchFn := c.bindLibraryMembership(libID, "is")
	if !matchFn(movieTitle) {
		t.Fatalf("expected bindLibraryMembership matchFn true for matched local movie")
	}

	// Unmatching invalidates browse cache immediately via OnMembershipChanged.
	movieFiles, err := lm.ListFilesInDir(ctx, root.ID, "Movies")
	if err != nil || len(movieFiles) != 1 {
		t.Fatalf("ListFilesInDir: %+v err=%v", movieFiles, err)
	}
	if err := lm.Unmatch(ctx, movieFiles[0].ID); err != nil {
		t.Fatal(err)
	}
	page, err := c.Browse(ctx, core.BrowseQuery{
		Filter: core.Filter{Type: core.TypeMovie, CatalogueSources: []string{source}},
		Limit:  10,
	})
	if err != nil || page.Total != 0 || len(page.Items) != 0 {
		t.Fatalf("after Unmatch: page=%+v err=%v (root=%s)", page, err, filepath.Base(rootDir))
	}
}
