package playback

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// The open-time episode check honours the later-season number the resolver
// proved, and only for that episode.
func TestSeasonSplitPassesOpenCheck(t *testing.T) {
	const name = "Boundary.Bay.S02E13.German.1080p.WEB.H264-GRP"
	title := &core.Title{Type: core.TypeEpisode, ShowTitle: "Boundary Bay", Season: 1, Episode: 13}
	rel := core.Release{Name: name, Info: releaseparse.Parse(name)}
	if releaseMatchesTitle(rel, title) {
		t.Fatal("unmapped release accepted")
	}
	rel.Target = &core.ReleaseTarget{CanonicalSeason: 1, CanonicalEpisode: 13, Season: 2, Episode: 13,
		Aliases: []core.EpisodeNumber{{Season: 2, Episode: 13}}, SeasonSplit: true}
	if !releaseMatchesTitle(rel, title) {
		t.Fatal("mapped release rejected")
	}
	title.Episode = 25
	if releaseMatchesTitle(rel, title) {
		t.Fatal("mapping accepted for another episode")
	}
}
