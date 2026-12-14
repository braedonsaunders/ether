package availability

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func probeFixture(t *testing.T, digital time.Duration) (*fixture, *int, *error) {
	t.Helper()
	x := setup(t)
	x.c.Availability.Verify = false
	x.c.Availability.CatchUp = false
	title := x.cat.titles[core.MovieKey(1)]
	title.Released = x.now.Add(-20 * 24 * time.Hour)
	title.IDs.IMDB = "tt0000001"
	x.cat.titles[title.Key] = title
	x.s.d.Catalog = probeCatalog{fakeCatalog: x.cat, homes: map[core.RatingKey]time.Time{title.Key: x.now.Add(digital)}}
	searches := new(int)
	fail := new(error)
	x.s.d.Search = func(context.Context, core.SearchRequest) ([]core.Release, error) {
		*searches++
		return nil, *fail
	}
	return x, searches, fail
}

func (x *fixture) cycleFor(t *testing.T, d time.Duration) {
	t.Helper()
	for end := x.now.Add(d); x.now.Before(end); x.now = x.now.Add(time.Minute) {
		if err := x.s.Cycle(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProbeCompletesOnceThenUsesFeed(t *testing.T) {
	x, searches, _ := probeFixture(t, 0)
	x.cycleFor(t, time.Minute)
	if *searches == 0 {
		t.Fatal("due title did not get a first look")
	}
	before := *searches
	x.now = x.now.Add(8 * time.Hour)
	x.cycleFor(t, time.Minute)
	if *searches != before {
		t.Fatal("completed first look was repeated")
	}
}

// A search that timed out backs off for probeRetry; a spent budget stays due.
func TestProbeRetriesIncompleteFirstLookOnce(t *testing.T) {
	for _, failure := range []error{context.DeadlineExceeded, core.ErrBudgetExhausted} {
		t.Run(failure.Error(), func(t *testing.T) {
			x, searches, answer := probeFixture(t, 0)
			*answer = failure
			x.cycleFor(t, time.Minute)
			first := *searches
			row, err := x.s.titleCheck(t.Context(), core.MovieKey(1))
			if err != nil || row.next.IsZero() || first == 0 {
				t.Fatalf("first look did not queue its retry: %+v %v", row, err)
			}
			x.now = row.next
			x.cycleFor(t, time.Minute)
			second := *searches
			row, err = x.s.titleCheck(t.Context(), core.MovieKey(1))
			if err != nil || !row.next.IsZero() || second <= first {
				t.Fatalf("first look was not settled after retry: %+v %v", row, err)
			}
			x.now = x.now.Add(3 * time.Hour)
			x.cycleFor(t, time.Minute)
			if *searches != second {
				t.Fatal("asked again after the one retry")
			}
		})
	}
}

func TestWatchlistProbeAfterGatePolicyChange(t *testing.T) {
	x, searches, _ := probeFixture(t, 0)
	x.c.Availability.MovieMode = config.ModePlayable
	ctx := t.Context()
	title := x.cat.titles[core.MovieKey(1)]
	if err := x.s.openGate(ctx, x.s.currentGatePolicy(), title.Key, x.f.sources[0].ID, x.now.Unix()); err != nil {
		t.Fatal(err)
	}
	x.f.sources[0].Generation = "replacement"
	ready, handled, err := x.s.WatchlistEvidence(ctx, &title)
	if err != nil || ready || !handled {
		t.Fatalf("watchlist result ready=%v handled=%v err=%v", ready, handled, err)
	}
	if err := x.s.probeDue(ctx, false); err != nil {
		t.Fatal(err)
	}
	if *searches == 0 {
		t.Fatal("the old gate blocked a fresh probe")
	}
}

// Due episodes are probed only while hidden shows wait for playable
// releases. Runs on SQLite and (ETHER_TEST_POSTGRES) PostgreSQL, where the
// episode switch once failed to bind ("unable to encode 1 ... for bool").
func TestDueTitleChecksIncludeEpisodesOnlyWhenAsked(t *testing.T) {
	x := setup(t)
	ctx := t.Context()
	nowTS := x.now.Unix()
	for _, row := range []struct {
		key  core.RatingKey
		kind string
	}{{core.MovieKey(7), "movie"}, {core.RatingKey(9_000_000_007), "episode"}} {
		if _, err := x.s.db.ExecContext(ctx, `INSERT INTO availability_title_checks(rating_key,kind,checked_at,next_check,anchor_ts,window_end_ts,priority,state,gate_policy) VALUES(?,?,?,?,?,?,?,'none',?)`,
			int64(row.key), row.kind, nowTS, nowTS-60, nowTS, 0, 1.0, "probe-test"); err != nil {
			t.Fatal(err)
		}
	}
	kinds := func(probeEpisodes bool) map[string]bool {
		t.Helper()
		due, err := x.s.dueTitleChecks(ctx, "probe-test", nowTS, probeEpisodes)
		if err != nil {
			t.Fatalf("probeEpisodes=%v: %v", probeEpisodes, err)
		}
		got := map[string]bool{}
		for _, d := range due {
			got[d.kind] = true
		}
		return got
	}
	if got := kinds(true); !got["movie"] || !got["episode"] {
		t.Fatalf("with episodes: due kinds %v, want movie and episode", got)
	}
	if got := kinds(false); !got["movie"] || got["episode"] {
		t.Fatalf("without episodes: due kinds %v, want movie only", got)
	}
}
