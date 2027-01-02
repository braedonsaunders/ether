package plex

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// pageLanguages are the audio tracks of the page's first copy.
func pageLanguages(media []map[string]any) (out []string) {
	for _, part := range media[0]["Part"].([]any) {
		streams, _ := part.(map[string]any)["Stream"].([]any)
		for _, st := range streams {
			if st := st.(map[string]any); st["streamType"] == float64(2) {
				code, _ := st["languageTag"].(string)
				out = append(out, code)
			}
		}
	}
	return out
}

// Ether has measured two copies of a title and is started again. The page lists the
// tracks of the copy that Play then opens.
func TestPageListsTheTracksThatPlayOpens(t *testing.T) {
	const better, lesser = 0, 1 // 1080p, 720p
	for _, tc := range []struct {
		name     string
		last     int // played last, by Auto
		audio    [2][]string
		position time.Duration
		silent   bool // the search does not answer after the restart
	}{
		{"a better copy came since", lesser, [2][]string{{"en"}, {"en", "de", "fr"}}, 0, false},
		{"the other one has the viewer's language and the search is silent", better, [2][]string{{"it"}, {"en", "de"}}, 0, true},
		{"the last one is the better one", better, [2][]string{{"en"}, {"en", "de", "fr"}}, 0, false},
		{"in the middle of the lesser one", lesser, [2][]string{{"en"}, {"en", "de", "fr"}}, 9 * time.Minute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newEtheLabWith(t, false, "", 3, true)
			all := slices.Clone(x.idx.releases[:2])
			all[lesser].Name = "Taskmaster.S03E05.720p.WEB-DL.DDP5.1.H.264-OTHER"
			all[lesser].Info = releaseparse.Parse(all[lesser].Name)
			x.height = map[string]int{all[lesser].ID: 720}
			x.audio = map[string][]string{all[better].ID: tc.audio[better], all[lesser].ID: tc.audio[lesser]}
			start := func(known []core.Release, position time.Duration) {
				x.idx.setSearchResult(known, nil)
				x.later.Add(int64(time.Hour))
				x.restart(t)
				x.f.state.set(ownerUser.ID, core.WatchStatus{Key: x.title.Key, ViewCount: 1, ViewOffset: position})
			}
			play := func() string {
				ps, err := x.mgr.Prepare(core.WithExplicitPlay(context.Background()), &ownerUser, x.title.Key, x.caps)
				if err != nil {
					t.Fatal(err)
				}
				return ps.Resolution.Release.ID
			}
			for _, i := range []int{1 - tc.last, tc.last} {
				start(all[i:i+1], 0)
				if _, err := x.db.Exec(`DELETE FROM playback_resume`); err != nil {
					t.Fatal(err)
				}
				if id := play(); id != all[i].ID {
					t.Fatalf("%s played, want %s", id, all[i].ID)
				}
			}
			start(all, tc.position)
			if tc.silent {
				x.idx.setSearchResult(nil, errors.New("no answer"))
			}
			first := pageLanguages(x.detail(t, "opened"))
			time.Sleep(time.Second)
			page := pageLanguages(x.detail(t, "a second later"))
			opens := play()
			t.Logf("page %v, then %v; Play opens %s %v", first, page, opens, x.audio[opens])
			if !slices.Equal(page, x.audio[opens]) {
				t.Errorf("the page lists %v, Play opens %s with %v", page, opens, x.audio[opens])
			}
		})
	}
}
