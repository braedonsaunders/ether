package debrid

import (
	"errors"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// A pack of several seasons gives an episode its own file, by the season's number or by
// the number from the start of the show, which in season 1 is the same. A season that
// its name claims and its files do not have is not found.
func TestChooseFileFromSeasonLists(t *testing.T) {
	ids := core.IDs{TMDB: 1396}
	for _, tc := range []struct {
		pack                      string
		files                     []string
		season, episode, absolute int
		want                      string
	}{
		{"[Group] Show S01 & S02 [1080p]", []string{"[Group] Show - 05 [1080p].mkv", "[Group] Show - 17 [1080p].mkv"}, 1, 5, 5, "[Group] Show - 05 [1080p].mkv"},
		{"[Group] Show S01 & S02 [1080p]", []string{"[Group] Show - 05 [1080p].mkv", "[Group] Show - 17 [1080p].mkv"}, 2, 5, 17, "[Group] Show - 17 [1080p].mkv"},
		{"[Group] Show S01 & S02 [1080p]", []string{"[Group] Show - 05 [1080p].mkv", "[Group] Show - 17 [1080p].mkv"}, 1, 5, 0, "[Group] Show - 05 [1080p].mkv"},
		{"[Group] Show S01 & S02 [1080p]", []string{"[Group] Show - 05 [1080p].mkv", "[Group] Show - 17 [1080p].mkv"}, 2, 5, 0, ""},
		{"Show S01 S06 1080p", []string{"Show.S01E05.1080p.mkv", "Show.S06E05.1080p.mkv"}, 6, 5, 0, "Show.S06E05.1080p.mkv"},
		{"Show S01 S06 1080p", []string{"Show.S01E05.1080p.mkv", "Show.S06E05.1080p.mkv"}, 3, 5, 0, ""},
		{"Show S01 S06 1080p", []string{"Season 1/05 - Name.mkv", "Season 6/05 - Name.mkv"}, 3, 5, 0, ""},
	} {
		var files []File
		for i, f := range tc.files {
			files = append(files, File{ID: f, Path: tc.pack + "/" + f, Size: int64(1000 + i)})
		}
		got, err := ChooseFile(files, &core.ReleaseTarget{Season: tc.season, Episode: tc.episode, AbsoluteEpisode: tc.absolute, Anime: strings.HasPrefix(tc.pack, "["), ExpectedIDs: ids, ReportedIDs: ids})
		if got.ID != tc.want || (err == nil) != (tc.want != "") || err != nil && !errors.Is(err, core.ErrWrongContent) {
			t.Errorf("S%02dE%02d of %q: %q, %v", tc.season, tc.episode, tc.pack, got.Path, err)
		}
	}
}
