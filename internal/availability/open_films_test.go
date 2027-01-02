package availability

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// whileItReads runs do once, when the next step of a pass begins to look for its titles.
func whileItReads(s *Service, do func()) {
	clock := s.now
	s.now = func() time.Time {
		s.now = clock
		do()
		return clock()
	}
}

// somebodyWrites stores a line, as a viewer's press does. The time only ends a hang.
func somebodyWrites(t *testing.T, s *Service, key, value string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO catalog_meta(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, key, value); err != nil {
		t.Errorf("nobody can write while the open titles are looked for: %v", err)
	}
}

func markedAgain(t *testing.T, s *Service) (n int) {
	t.Helper()
	if err := s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM availability_gate WHERE policy LIKE 'again:%'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// After an update the open titles are looked for once, which takes half a minute on a
// large library and a slow disk. Whoever presses something then isn't held up by it.
func TestLookingForOpenTitlesHoldsNobodyUp(t *testing.T) {
	const films = openFilmsBatch + 3
	setup := func(t *testing.T) *Service {
		x, _ := filmFixture(t)
		exec := func(query string, args ...any) {
			t.Helper()
			if _, err := x.s.db.ExecContext(t.Context(), query, args...); err != nil {
				t.Fatal(err)
			}
		}
		for i := range films {
			key := int64(core.MovieKey(int64(i + 1)))
			exec(`INSERT INTO catalog_titles(key,type,title,released_ts,year) VALUES(?,'movie','Harbor Lights',?,2026)`, key, x.now.AddDate(0, 0, -30).Unix())
			exec(`INSERT INTO catalog_home_release(key,checked,theatrical) VALUES(?,1,1)`, key)
			exec(`INSERT INTO availability_gate(policy,rating_key,source_id,first_playable_at,updated_at,closed) VALUES('older settings',?,'f',1,1,0)`, key)
		}
		return x.s
	}
	step := func(t *testing.T, s *Service, marked int, done bool) {
		t.Helper()
		if err := s.judgeOpenFilmsAgain(t.Context()); err != nil {
			t.Fatal(err)
		}
		if n := markedAgain(t, s); n != marked || s.filmsRejudged != done {
			t.Fatalf("%d films marked and done=%v, want %d and %v", n, s.filmsRejudged, marked, done)
		}
	}
	t.Run("films", func(t *testing.T) {
		s := setup(t)
		whileItReads(s, func() { somebodyWrites(t, s, "a press", "1") })
		step(t, s, openFilmsBatch, false)
		s.filmsRejudged, s.carryReview = false, gateCarryReview{} // as after a stop
		whileItReads(s, func() { somebodyWrites(t, s, "a press", "1") })
		step(t, s, films, true)
	})
	t.Run("films, another server is faster", func(t *testing.T) {
		s := setup(t)
		whileItReads(s, func() {
			somebodyWrites(t, s, filmRulePass, fmt.Sprintf(`{"rule":%d,"cursor":"%d"}`, filmRule, int64(core.MovieKey(openFilmsBatch))))
		})
		step(t, s, 0, false) // its step isn't made twice
		step(t, s, films-openFilmsBatch, true)
	})
	t.Run("episodes", func(t *testing.T) {
		x := newEpisodeServer(t, time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC))
		x.series(1, "Copper Field", "2026-12-10")
		if err := x.svc.openGate(t.Context(), "older settings", core.EpisodeKey(1, 2, 1), "f", x.now.Unix()); err != nil {
			t.Fatal(err)
		}
		x.svc.feedAgain = feedRereading{due: x.now} // the stored feed has been read again
		whileItReads(x.svc, func() { somebodyWrites(t, x.svc, "a press", "1") })
		if err := x.svc.judgeOpenEpisodesAgain(t.Context()); err != nil {
			t.Fatal(err)
		}
		if n := markedAgain(t, x.svc); n != 1 || !x.svc.episodesRejudged {
			t.Fatalf("%d episodes marked and done=%v, want the one", n, x.svc.episodesRejudged)
		}
	})
}
