package collections

import (
	"log/slog"
	"net/http"
	"testing"
	"time"
)

func TestPassingAniListMissingArrays(t *testing.T) {
	for _, tc := range []struct {
		lists string
		valid bool
	}{
		{`null`, false},
		{`[{"name":"Watching"}]`, false},
		{`[{"name":"Watching","entries":null}]`, false},
		{`[]`, true},
		{`[{"name":"Watching","entries":[]}]`, true},
	} {
		tr := &passingListTransport{body: `{"data":{"MediaListCollection":{"hasNextChunk":false,"lists":` + tc.lists + `}}}`}
		s := &Service{web: newWebClient(&http.Client{Transport: tr}, "Ether/test", time.Now), bases: ExternalBases{AniListAPI: "https://fixture.invalid"}, now: time.Now, log: slog.Default()}
		s.anime.ids = map[int64]animeIDs{1: {show: 1}}
		s.anime.loaded = s.now()
		refs, err := s.fetchAniList(t.Context(), "https://anilist.co/user/kai/animelist")
		if (err == nil) != tc.valid || len(refs) != 0 {
			t.Errorf("lists %s returned %v, %v", tc.lists, refs, err)
		}
	}
}
