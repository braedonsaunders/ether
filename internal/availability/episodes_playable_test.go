package availability

import (
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// A newly opened episode gate tells the cache, once, before openGate
// returns; movies and repeated observations of an open gate do not.
func TestOpenGateReportsNewlyPlayableEpisodes(t *testing.T) {
	x := setup(t)
	var got [][]core.RatingKey
	x.s.d.EpisodesPlayable = func(keys []core.RatingKey) { got = append(got, keys) }
	gp := x.s.currentGatePolicy()
	ep := core.EpisodeKey(77, 1, 5)
	for _, key := range []core.RatingKey{core.MovieKey(1), ep, ep} {
		if err := x.s.openGate(t.Context(), gp, key, "f", x.now.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 1 || len(got[0]) != 1 || got[0][0] != ep {
		t.Fatalf("reported %v, want one report of [%v]", got, ep)
	}
}

// One batch opens a movie and a new episode and upgrades the source of an
// episode that was already open. Only the new episode is reported.
func TestMixedGateBatchReportsOnlyOpenedEpisodes(t *testing.T) {
	x := setup(t)
	r := resolver.New(nil, nil, nil, x.c, resolver.Options{})
	defer r.Close()
	x.s.d.Validator = suitabilityValidator{x.v, r}
	ctx := t.Context()
	open, fresh := core.EpisodeKey(7, 1, 1), core.EpisodeKey(7, 1, 2)
	titles := map[core.RatingKey]*core.Title{
		core.MovieKey(1): {Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Film", Year: 2020, Released: x.now.Add(-time.Hour)},
		open:             {Key: open, Type: core.TypeEpisode, Title: "First", ShowTitle: "Series", Season: 1, Episode: 1, Released: x.now.Add(-time.Hour)},
		fresh:            {Key: fresh, Type: core.TypeEpisode, Title: "Second", ShowTitle: "Series", Season: 1, Episode: 2, Released: x.now.Add(-time.Hour)},
	}
	names := map[core.RatingKey]string{core.MovieKey(1): "Film.2020.1080p.WEB-DL", open: "Series.S01E01.1080p.WEB-DL", fresh: "Series.S01E02.1080p.WEB-DL"}
	feed := x.f.sources[0]
	for key, title := range titles {
		rel := core.Release{ID: names[key], Name: names[key], Indexer: "Fake", Protocol: core.ProtocolUsenet}
		payload, err := x.s.encode(rel)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := x.s.db.ExecContext(ctx, `INSERT INTO availability_releases
			(rating_key,id,source_id,generation,state,policy,protocol,first_seen,last_seen,verified_at,payload,title,name)
			VALUES (?,?,?,?,'verified',?,?,?,?,?,?,?,?)`,
			key, rel.ID, feed.ID, feed.Generation, x.s.policy(), rel.Protocol, x.now.Unix(), x.now.Unix(), x.now.Unix(), payload, title.Title, rel.Name); err != nil {
			t.Fatal(err)
		}
	}
	input := x.s.discoverySnapshot()
	// The first episode is already visible on search evidence alone.
	if err := x.s.openGate(ctx, input.gatePolicy, open, searchEvidenceSource, x.now.Unix()); err != nil {
		t.Fatal(err)
	}
	var got [][]core.RatingKey
	x.s.d.EpisodesPlayable = func(keys []core.RatingKey) { got = append(got, keys) }
	accepted := map[core.RatingKey]bool{}
	for range 2 {
		if err := x.s.reopenRetainedGates(ctx, titles, input.sources.byID, input, accepted); err != nil {
			t.Fatal(err)
		}
	}
	if len(accepted) != 3 {
		t.Fatalf("the batch opened %v, want all three titles", accepted)
	}
	if len(got) != 1 || !slices.Equal(got[0], []core.RatingKey{fresh}) {
		t.Fatalf("reported %v, want one report of [%v]", got, fresh)
	}
}
