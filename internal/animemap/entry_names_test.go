package animemap

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestEntryNamesSnapshot(t *testing.T) {
	xml, err := parseAnimeListsRecords(strings.NewReader(`<anime-list><anime anidbid="1" tmdbtv="2" tmdbseason="1"><name>  Series  </name></anime></anime-list>`))
	if err != nil {
		t.Fatal(err)
	}
	aodb, err := parseOfflineDatabaseRecords(strings.NewReader(`{"data":[{"sources":["https://anidb.net/anime/1"],"episodes":12,"type":"TV","title":"SERIES","synonyms":["Alias"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	idx := buildIndex(nil, xml, aodb)
	s := New(Options{CacheDir: t.TempDir()})
	if err := s.writeDiskCache(idx, time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	req := core.SearchRequest{Type: core.TypeEpisode, Anime: true, Season: 1, IDs: core.IDs{TMDB: 2}}
	got, _ := s.EntriesCached(req)
	if len(got) != 1 || !slices.Equal(got[0].Names, []string{"Series", "Alias"}) || got[0].EpisodeCount != 12 {
		t.Fatal(got)
	}
	before, err := os.ReadFile(s.cacheFilePath())
	if err != nil {
		t.Fatal(err)
	}
	s.opts.MaxBytes = int64(len(before) - 1)
	if s.writeDiskCache(idx, time.Unix(1, 0)) == nil {
		t.Fatal("oversized snapshot written")
	}
	after, err := os.ReadFile(s.cacheFilePath())
	if err != nil || string(before) != string(after) {
		t.Fatal("readable snapshot replaced", err)
	}
	var names []string
	for i := range 300 {
		names = append(names, fmt.Sprint(i))
	}
	if n := len(entryNames([]string{strings.Repeat("x", 513)}, names...)); n != 128 {
		t.Fatal(n)
	}
}

func TestEntryNamesJoin(t *testing.T) {
	for _, ambiguous := range []bool{false, true} {
		fribb := &rawRecord{ids: map[string]int64{AniDB: 10}, tmdbTV: []int64{7}, hasSeason: true, season: 1, kind: "TV"}
		xml := &rawRecord{ids: map[string]int64{AniDB: 10}, names: []string{"XML name"}}
		aodb := &rawRecord{ids: map[string]int64{AniDB: 10}, names: []string{"Offline name"}, episodes: 12}
		xs, as := []*rawRecord{xml}, []*rawRecord{aodb}
		if ambiguous {
			xs = append(xs, &rawRecord{ids: xml.ids, names: []string{"Other"}})
			as = append(as, &rawRecord{ids: aodb.ids, names: []string{"Other"}})
		}
		got := buildIndex([]*rawRecord{fribb}, xs, as).shows[7][0]
		if ambiguous {
			if len(got.Names) != 0 || got.EpisodeCount != 0 {
				t.Fatal(got)
			}
		} else if !slices.Equal(got.Names, []string{"XML name", "Offline name"}) || got.EpisodeCount != 12 {
			t.Fatal(got)
		}
	}
}

func TestEntryNamesLegacyCache(t *testing.T) {
	s := New(Options{CacheDir: t.TempDir()})
	if err := os.WriteFile(s.cacheFilePath(), []byte(`{"version":1,"savedAt":1,"shows":{"7":[{"ids":{"mal":12},"season":1,"offset":3,"kind":"TV"}]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	req := core.SearchRequest{Type: core.TypeEpisode, Anime: true, Season: 1, Episode: 4, IDs: core.IDs{TMDB: 7}}
	rows, _ := s.EntriesCached(req)
	if len(rows) != 1 || len(rows[0].Names) != 0 || rows[0].EpisodeCount != 0 || rows[0].Offset != 3 || rows[0].IDs[MAL] != 12 {
		t.Fatal(rows)
	}
}
