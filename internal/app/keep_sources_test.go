package app

import (
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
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

// Keep's own store asks the settings of this server: a season that no profile has a source
// for says so, and no search is begun for it.
func TestSeasonOfAnAppWithoutSources(t *testing.T) {
	a := newKeptApp(t)
	ctx, show := t.Context(), a.show(5, "Harbour", 51, 52)
	if _, err := a.keptService().KeepShow(ctx, keep.Principal{ID: 1, Owner: true}, show.Key, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.ExecContext(ctx, `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,1,'n',1) ON CONFLICT(id) DO UPDATE SET epoch=1,node_id='n'`); err != nil {
		t.Fatal(err)
	}
	leader := a.keepRunner.Store.AsLeader("n", 1)
	for done := false; !done; {
		k, err := leader.Find(ctx, show.Key, keep.ScopeShow, keep.AutoSlot)
		if err != nil {
			t.Fatal(err)
		}
		if _, done, err = leader.ReconcileShow(ctx, k.ID, a.catalog.StoredEpisodeList, 50); err != nil {
			t.Fatal(err)
		}
	}
	term := a.keepRunner.Seasons.Term(leader)
	term.AddsOn, term.Takers = func() bool { return true }, nil // else it waits for an account first
	for did, turns := true, 0; did; turns++ {
		var err error
		if did, _, err = term.Next(ctx); err != nil || turns > 20 {
			t.Fatal(turns, err)
		}
	}
	waits, searches := "", 0
	if err := a.db.QueryRowContext(ctx, `SELECT waits,(SELECT COUNT(*) FROM keep_season_searches) FROM keep_seasons WHERE season=1`).Scan(&waits, &searches); err != nil || waits != keep.SeasonWaitsNoSource || searches != 0 {
		t.Errorf("waits for %q after %d searches, %v", waits, searches, err)
	}
}
