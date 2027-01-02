package personalize

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// The newest files in a local folders library are matched to TMDB, so they
// carry TMDB rating keys, and new or foreign releases have few votes. The
// feed curation must not thin that library's Recently Added (issue #1893).
func recentlyAddedFixture() (*Taste, map[core.LibraryID]core.PageLibrary, func(hubID string, good int) core.HomeRow) {
	ts := &Taste{Language: map[string]float64{"en": 1}}
	libs := map[core.LibraryID]core.PageLibrary{
		5: {ID: 5, Name: "Movies", MediaType: core.TypeMovie, Local: true},
		6: {ID: 6, Name: "Catalogue", MediaType: core.TypeMovie},
	}
	row := func(hubID string, good int) core.HomeRow {
		r := core.HomeRow{HubID: hubID, Kind: KindRecentlyAdded}
		for i := range 12 {
			t := core.Title{Key: core.MovieKey(int64(1000 + i)), Type: core.TypeMovie, Language: "ja", VoteCount: 12}
			if i%2 == 0 {
				t.Language = "en" // watched language, still too few votes
			}
			if i < good {
				t.Language, t.VoteCount = "en", 5000
			}
			r.Items = append(r.Items, t)
		}
		r.Hub.Items = r.Items
		return r
	}
	return ts, libs, row
}

func TestLocalLibraryRecentlyAddedNotCurated(t *testing.T) {
	ts, libs, row := recentlyAddedFixture()
	pl := compilePage(core.RowPage{Key: core.LibraryPage(5, "recommended")}, false, 1, libs)
	got := curateRecentlyAddedRows([]core.HomeRow{row("movie.recentlyadded.5", 0)}, pl, 1, core.HubContext{SectionID: 5}, ts)
	if len(got) != 1 || got[0].Hidden || len(got[0].Items) != 12 || len(got[0].Hub.Items) != 12 {
		t.Fatalf("local library Recently Added = %+v, want all 12 titles", got)
	}
}

func TestHomeLocalLibraryRecentlyAddedNotCurated(t *testing.T) {
	ts, libs, row := recentlyAddedFixture()
	pl := compilePage(core.RowPage{Key: core.PageHome}, false, 1, libs)
	rows := []core.HomeRow{row("movie.recentlyadded.5", 0), row("movie.recentlyadded.5@5", 0), row("library.recent.5", 0), row("vela.hero.recently-added.5", 0)}
	libRow := row("custom.row", 0)
	libRow.Library = 5
	rows = append(rows, libRow)
	got := curateRecentlyAddedRows(rows, pl, 1, core.HubContext{HomeScoped: true}, ts)
	if len(got) != 5 {
		t.Fatalf("Home kept %d local Recently Added rows, want 5", len(got))
	}
	for _, r := range got {
		if r.Hidden || len(r.Items) != 12 {
			t.Fatalf("Home %s = %d titles (hidden %v), want 12", r.HubID, len(r.Items), r.Hidden)
		}
	}
}

func TestCatalogueLibraryRecentlyAddedStillCurated(t *testing.T) {
	ts, libs, row := recentlyAddedFixture()
	pl := compilePage(core.RowPage{Key: core.PageHome}, false, 1, libs)
	got := curateRecentlyAddedRows([]core.HomeRow{row("movie.recentlyadded.6", 4)}, pl, 1, core.HubContext{HomeScoped: true}, ts)
	if len(got) != 1 || len(got[0].Items) != 4 || len(got[0].Hub.Items) != 4 {
		t.Fatalf("catalogue Recently Added = %+v, want the 4 trusted titles", got)
	}
	if got := curateRecentlyAddedRows([]core.HomeRow{row("movie.recentlyadded.6", 0)}, pl, 1, core.HubContext{HomeScoped: true}, ts); len(got) != 0 {
		t.Fatalf("catalogue Recently Added with nothing for the viewer kept %+v", got)
	}
}
