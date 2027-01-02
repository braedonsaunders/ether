package availability

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// Evidence from an indexer that is no longer configured is missing evidence,
// not a rejection: replacing or removing the indexer that opened a title's
// gate must leave the earlier admission carried.
func TestCarriedGateSurvivesRemovedSource(t *testing.T) {
	x := setup(t)
	t.Cleanup(x.s.Close)
	ctx := t.Context()
	x.c.Availability.Monitor = false
	x.c.Availability.Verify = true
	x.c.Availability.MovieMode = config.ModePlayable

	c, err := catalog.New(x.s.db, nil, x.c.Catalog, nil, catalog.WithNow(func() time.Time { return x.now }))
	if err != nil {
		t.Fatal(err)
	}
	x.s.d.Catalog = c

	movie := x.cat.titles[core.MovieKey(1)]
	if err := c.UpsertTitle(ctx, movie, true); err != nil {
		t.Fatal(err)
	}
	old := x.f.sources[0]
	oldPolicy := x.s.currentGatePolicy()
	if err := x.s.openGate(ctx, oldPolicy, movie.Key, old.ID, x.now.Unix()); err != nil {
		t.Fatal(err)
	}
	release := x.release("old")
	release.Name = movie.Title
	if err := x.s.remember(ctx, old, movie, release, x.s.policy()); err != nil {
		t.Fatal(err)
	}

	// The same indexer is added again under a new id and the old entry is removed.
	replacement := old
	replacement.ID = old.ID + "-direct"
	x.f.sources = []core.ReleaseFeed{replacement}
	newPolicy := x.s.currentGatePolicy()
	if newPolicy == oldPolicy {
		t.Fatal("replacing the indexer did not change the policy hash")
	}

	assertVisible := func(when string) {
		t.Helper()
		if got := x.s.FilterDiscovery(ctx, []core.Title{movie}); len(got) != 1 {
			t.Fatalf("%s: detail hid the carried admission", when)
		}
	}
	assertVisible("after the indexer change")
	if err := x.s.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.reviewCarriedGates(ctx); err != nil {
		t.Fatal(err)
	}
	var closed int
	if err := x.s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM availability_gate WHERE policy=? AND rating_key=? AND closed=1`,
		newPolicy, int64(movie.Key)).Scan(&closed); err != nil {
		t.Fatal(err)
	}
	if closed != 0 {
		t.Fatal("carry review closed the gate on evidence from a removed indexer")
	}
	assertVisible("after the carry review")
}

// reviewCarried has the review decide about every title that other settings opened.
func (x *fixture) reviewCarried(t *testing.T) {
	t.Helper()
	x.s.carryReview.next = time.Time{}
	if err := x.s.reviewAllCarriedGates(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// A film that was shown before an update or a change of the settings is in a row until the
// review has judged its copies. Its page and its poster say the same as the row all the
// time: a card that can't be opened is worse than either answer.
func TestRowAndPageJudgeAFilmAlike(t *testing.T) {
	const cam = "Harbor.Lights.2026.1080p.HDCAM.x264-GRPE"
	for name, tc := range map[string]struct {
		copies []string
		older  bool // the indexer's settings were changed since
		stays  bool
	}{
		"filmed in a cinema":                                 {copies: []string{cam}},
		"filmed in a cinema, named WEB":                      {copies: []string{screenNamedWeb}},
		"a real copy among those":                            {copies: []string{screenNamedWeb, cam, realHomeCopy}, stays: true},
		"no copy stored any more":                            {stays: true},
		"real, from before the indexer's settings changed":   {copies: []string{realHomeCopy}, older: true, stays: true},
		"filmed, from before the indexer's settings changed": {copies: []string{screenNamedWeb}, older: true},
	} {
		t.Run(name, func(t *testing.T) {
			x, key := filmFixture(t)
			film := x.cat.titles[key]
			for _, name := range tc.copies {
				posted := x.now.AddDate(0, 0, -20) // the film's first week in cinemas
				if name == realHomeCopy {
					posted = x.now.AddDate(0, 0, -2)
				}
				if err := x.s.remember(t.Context(), x.f.sources[0], film, core.Release{ID: name, Name: name, Indexer: "Fake", NZBURL: "https://secret.invalid/a", PubDate: posted}, x.s.policy()); err != nil {
					t.Fatal(err)
				}
			}
			if tc.older {
				x.exec(t, `UPDATE availability_releases SET generation='older'`)
			}
			x.exec(t, `INSERT INTO availability_gate(policy,rating_key,source_id,first_playable_at,updated_at,closed) VALUES('other settings',?,'f',1,1,0)`, int64(key))
			alike := func(when string, want bool) {
				t.Helper()
				row := len(x.s.FilterDiscovery(core.WithPublishedAvailability(t.Context()), []core.Title{film})) == 1
				page := len(x.s.FilterDiscovery(t.Context(), []core.Title{film})) == 1
				now := len(x.s.FilterDiscoveryCurrent(t.Context(), []core.Title{film})) == 1
				if row != want || page != want || now != want {
					t.Errorf("%s: in a row %v, on its page %v, asked anew %v, want %v", when, row, page, now, want)
				}
			}
			alike("before the review", true)
			x.reviewCarried(t)
			alike("after it", tc.stays)
		})
	}
}

// The review doesn't stop after its first part: all titles are decided in one go.
func TestReviewOfCarriedFilmsRunsThrough(t *testing.T) {
	x, first := filmFixture(t)
	const films = 50
	for i := range films {
		film := x.cat.titles[first]
		film.Key = core.MovieKey(int64(100 + i))
		x.cat.titles[film.Key] = film
		r := core.Release{ID: film.Key.String(), Name: screenNamedWeb, Indexer: "Fake", NZBURL: "https://secret.invalid/a", PubDate: x.now.AddDate(0, 0, -20)}
		if err := x.s.remember(t.Context(), x.f.sources[0], film, r, x.s.policy()); err != nil {
			t.Fatal(err)
		}
		x.exec(t, `INSERT INTO availability_gate(policy,rating_key,source_id,first_playable_at,updated_at,closed) VALUES('other settings',?,'f',1,1,0)`, int64(film.Key))
	}
	if err := x.s.cycle(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	var closed int
	if err := x.s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM availability_gate WHERE policy=? AND closed=1`, x.s.currentGatePolicy()).Scan(&closed); err != nil {
		t.Fatal(err)
	}
	if closed != films {
		t.Fatalf("%d of %d films decided", closed, films)
	}
}
