package availability

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A stored judgement of a feed's release does not outlive what it was judged by.
func TestTitleDigestCoversTheEpisodesFacts(t *testing.T) {
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	episode := core.Title{Key: core.EpisodeKey(77, 1, 1), Type: core.TypeEpisode, ShowKey: core.ShowKey(77), ShowTitle: "Paper Lanterns", ShowYear: 2024, Season: 1, Episode: 1, Released: now}
	before := titleDigest(&episode, now)
	for name, change := range map[string]func(*core.Title){
		"the date it is out":  func(t *core.Title) { t.Released = now.AddDate(0, 0, 7) },
		"its broadcast":       func(t *core.Title) { t.EpisodeAirDate = now.AddDate(0, 0, 7) },
		"the season's name":   func(t *core.Title) { t.SeasonTitle = "Winter Garden" },
		"the show's year":     func(t *core.Title) { t.ShowYear = 2025 },
		"the episode's title": func(t *core.Title) { t.Title = "The Blue Harbour" },
	} {
		changed := episode
		change(&changed)
		if titleDigest(&changed, now) == before {
			t.Errorf("%s is not part of a stored judgement", name)
		}
	}
}
