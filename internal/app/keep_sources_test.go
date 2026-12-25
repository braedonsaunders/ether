package app

import (
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
)

// Keep is told of a source once a profile may use it, so that a setting which lets one in
// wakes the seasons that had nobody to ask, as a new indexer does.
func TestTorrentsForKeep(t *testing.T) {
	c := config.Config{Indexers: []config.Indexer{{ID: "a", Protocol: "torrent", Enabled: true}, {ID: "chosen", Protocol: "torrent", Enabled: true, OnlyWhereChosen: true},
		{ID: "off", Protocol: "torrent"}, {ID: "news", Enabled: true}, {ID: "links", Kind: config.IndexerKindAddon, Plugin: "links", Enabled: true},
		{ID: "prowlarr-7", Protocol: "torrent", Enabled: true}, {ID: "own", Kind: config.IndexerKindAddon, Plugin: "own", OwnLibrary: true, Enabled: true}}}
	c.Quality.Profiles = []core.QualityProfile{{Name: "HD"}, {Name: "4K", Sources: &core.ReleaseSources{Indexers: []string{"chosen"}}}}
	limit := func(s *core.ReleaseSources) {
		c.Keep.Versions = []config.KeepVersion{{ID: config.KeepVersionHousehold, Sources: s}}
	}
	for _, tc := range []struct {
		keep        *core.ReleaseSources
		prowlarrOff bool
		want        string
	}{
		{nil, false, "map[4K:[chosen] HD:[a links prowlarr-7]]"},
		{nil, true, "map[4K:[chosen] HD:[a links]]"},
		{&core.ReleaseSources{Indexers: []string{"chosen"}}, false, "map[4K:[chosen] HD:[chosen]]"},
		{&core.ReleaseSources{From: core.SourcesDebrid}, false, "map[4K:[chosen] HD:[a links prowlarr-7]]"},
		{&core.ReleaseSources{From: core.SourcesUsenet}, false, "map[4K:[] HD:[]]"}, // of an add-on only NZBs
		{&core.ReleaseSources{From: core.SourcesUsenet, Indexers: []string{"links"}}, false, "map[4K:[] HD:[]]"},
		{&core.ReleaseSources{Indexers: []string{"off"}}, false, "map[4K:[] HD:[]]"},
	} {
		limit(tc.keep)
		c.Prowlarr.Disabled = tc.prowlarrOff
		m := newznab.NewManager(nil, c.EffectiveIndexers(), newznab.Options{})
		if got := fmt.Sprint(torrentsForKeep(c, m)); got != tc.want {
			t.Errorf("with %+v: %s, want %s", tc.keep, got, tc.want)
		}
		m.Close()
	}
}
