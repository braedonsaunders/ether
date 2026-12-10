package stremio

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestAnimeConversionRetainsNames(t *testing.T) {
	req := core.SearchRequest{Type: core.TypeEpisode, Anime: true, Season: 1, Episode: 1, Title: "Mushoku Tensei"}
	good, bad := "Mushoku Tensei S01E01 [1080p]", "Mushoku Tensei II - 01"
	for _, row := range [][3]string{{"", bad, good}, {good, bad, good}, {bad, good, good}, {good, good, bad}} {
		streams := []stream{{Description: row[1], BehaviorHints: behaviorHints{Filename: row[2] + ".mkv"}, ReleaseLabel: row[0], InfoHash: strings.Repeat("a", 40)}}
		releases, _, _ := convertWith(streams, req, false, convertOptions{})
		if len(releases) != 1 {
			t.Fatalf("lost %v", row)
		}
		r := releases[0]
		if r.FileName != row[2] || (row[0] != "" && r.Name != row[0]) || (r.TorrentName != row[1] && r.Name != row[1] && r.FileName != row[1]) {
			t.Fatalf("lost identity in %v: %q, %q, %q", row, r.Name, r.TorrentName, r.FileName)
		}
	}
}
