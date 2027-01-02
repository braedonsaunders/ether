package resolver

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// The German spelling of a title costs a request at every indexer, so only a German
// title or a server in a German-speaking country asks for it.
func TestWhoAsksForTheGermanSpelling(t *testing.T) {
	for _, tc := range []struct {
		language, region, title string
		want                    bool
	}{
		{"en-US", "US", "de", true},
		{"en-US", "US", "sv", false},
		{"en-US", "US", "", false},
		{"de-DE", "DE", "sv", true},
		{"en-US", "AT", "tr", true},
		{"fr-FR", "FR", "fr", false},
	} {
		cfg := config.Defaults(t.TempDir())
		cfg.Catalog.Language, cfg.Catalog.Region = tc.language, tc.region
		s := New(nil, nil, nil, cfg, Options{})
		for _, title := range []*core.Title{
			{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Gönül", Language: tc.title},
			{Key: core.EpisodeKey(2, 1, 1), Type: core.TypeEpisode, ShowTitle: "Gönül", Season: 1, Episode: 1, Language: tc.title},
		} {
			if got := s.searchRequest(t.Context(), title).GermanSpelling; got != tc.want {
				t.Errorf("a server in %s %s, a %s title in %q: %t, want %t", tc.language, tc.region, title.Type, tc.title, got, tc.want)
			}
			if got := s.titleSearchRequest(title).GermanSpelling; got != tc.want {
				t.Errorf("the shared search differs: %t, want %t", got, tc.want)
			}
		}
		_ = s.Close()
	}
}
