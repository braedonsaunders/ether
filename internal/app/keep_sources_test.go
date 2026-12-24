package app

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// Keep is told of a source once a profile may use it, so that a setting which lets one in
// wakes the seasons that had nobody to ask, as a new indexer does.
func TestTorrentsForKeep(t *testing.T) {
	c := config.Config{Indexers: []config.Indexer{{ID: "a", Protocol: "torrent", Enabled: true}, {ID: "chosen", Protocol: "torrent", Enabled: true, OnlyWhereChosen: true},
		{ID: "off", Protocol: "torrent"}, {ID: "news", Enabled: true}}}
	c.Quality.Profiles = []core.QualityProfile{{Name: "HD"}, {Name: "4K", Sources: &core.ReleaseSources{Indexers: []string{"chosen"}}}}
	limit := func(s *core.ReleaseSources) {
		c.Keep.Versions = []config.KeepVersion{{ID: config.KeepVersionHousehold, Sources: s}}
	}
	for _, tc := range []struct {
		keep *core.ReleaseSources
		want string
	}{
		{nil, "a HD, chosen 4K"},
		{&core.ReleaseSources{Indexers: []string{"chosen"}}, "chosen HD, chosen 4K"},
		{&core.ReleaseSources{From: core.SourcesDebrid}, "a HD, chosen 4K"},
		{&core.ReleaseSources{From: core.SourcesUsenet}, ""},
		{&core.ReleaseSources{Indexers: []string{"off"}}, ""},
	} {
		limit(tc.keep)
		if got := strings.Join(torrentsForKeep(c), ", "); got != tc.want {
			t.Errorf("with %+v: %q, want %q", tc.keep, got, tc.want)
		}
	}
}
