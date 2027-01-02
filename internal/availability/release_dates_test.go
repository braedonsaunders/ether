package availability

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/store"
)

// datedCatalog answers for a film's release dates when it is asked.
type datedCatalog struct {
	*fakeCatalog
	theatrical bool
	asked      int
}

func (c *datedCatalog) ReadReleaseDates(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	c.asked++
	title := c.titles[key]
	title.HomeReleaseChecked, title.TheatricalReleaseKnown = true, c.theatrical
	if !c.theatrical {
		title.NoCinemaRelease, title.HomeVideoReleased = true, title.Released.AddDate(0, 0, 20)
	}
	c.titles[key] = title
	return &title, nil
}

type publicationValidator struct{ fakeValidator }

func (v *publicationValidator) FeedCandidate(_ context.Context, t *core.Title, r core.Release) (core.Release, string, error) {
	r.Info.Source = core.SourceWEBDL // the stored copy does not keep it
	r.Name = "Film.2020.1080p.NF.WEB-DL.DDP5.1.H.264-GRP"
	judged := releasepolicy.DefaultFilmRule.Judge(t, []releasepolicy.FilmCopy{{Release: r, Posted: releasepolicy.PostedAt(r), Fits: true}}, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	if judged.Copies[0].Use == releasepolicy.CopyDoubted {
		return r, releasepolicy.PostedBeforeHomeRelease, nil
	}
	return r, "", nil
}

// A copy of a recent film is judged with the film's dates, which are read
// first when nobody has yet.
func TestFoundCopiesReadTheFilmsDatesFirst(t *testing.T) {
	for _, theatrical := range []bool{true, false} {
		x := setup(t)
		for key, title := range x.cat.titles {
			title.Year = 0 // the fixture's year is years before its date
			x.cat.titles[key] = title
		}
		cat := &datedCatalog{fakeCatalog: x.cat, theatrical: theatrical}
		x.s.d.Catalog, x.s.d.Validator = cat, &publicationValidator{}
		web := x.release("web")
		web.PubDate = x.now
		x.f.pages = [][]core.Release{{web}}
		if err := x.s.Cycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		status, err := x.s.Status(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		want := "verified"
		if theatrical {
			want = "policy"
		}
		if cat.asked != 1 || status.Counts[want] != 1 {
			t.Fatalf("in cinemas=%v: asked %d times, %v, want one %s", theatrical, cat.asked, status.Counts, want)
		}
	}
}

// Updating from v0.4.1 hides no film at once. Only those known to be in cinemas are
// judged again from their saved copies, in both rechecks, and stay visible until
// then.
func TestUpgradeKeepsFilmsWithUnreadDates(t *testing.T) {
	const day = 86400
	now := time.Now().Unix()
	recent, old := now-7*day, now-40*365*day
	films := []struct {
		name             string
		released, home   int64
		year             int
		read, theatrical bool
		open             bool
	}{
		{name: "never read", released: recent, open: true},
		{name: "in cinemas", released: recent, read: true, theatrical: true},
		{name: "only on TV", released: recent, read: true, open: true},
		{name: "out in two days", released: recent, read: true, theatrical: true, home: now + 2*day, open: true},
		{name: "out later", released: recent, read: true, theatrical: true, home: now + 9*day},
		{name: "out later, long after cinemas", released: now - 200*day, read: true, theatrical: true, home: now + 9*day},
		{name: "old, no home date", released: old, read: true, theatrical: true, open: true},
		{name: "old, only back in cinemas", released: recent, year: 1985, read: true, theatrical: true, open: true},
		{name: "old, new edition ahead", released: old, read: true, theatrical: true, home: now + 90*day, open: true},
	}
	for name, recheck := range map[string]func(store.Dialect) store.BackfillChunk{
		"publication": moviePublicationChunk, "cache answers without files": torrentFileEvidenceChunk,
	} {
		t.Run(name, func(t *testing.T) {
			ctx, db := t.Context(), store.OpenTest(t)
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			for i, film := range films {
				key := int64(core.MovieKey(int64(i + 1)))
				exec(`INSERT INTO catalog_titles(key,type,title,released_ts,year) VALUES(?,'movie','Film',?,?)`, key, film.released, film.year)
				if film.read {
					theatrical := 0
					if film.theatrical {
						theatrical = 1
					}
					exec(`INSERT INTO catalog_home_release(key,checked,theatrical) VALUES(?,1,?)`, key, theatrical)
				}
				if film.home != 0 {
					exec(`INSERT INTO catalog_home_release_dates(key,country,kind,released_ts) VALUES(?,'US',4,?)`, key, film.home)
				}
				exec(`INSERT INTO catalog_home_release_sources(key) VALUES(?)`, key)
				exec(`INSERT INTO availability_gate(policy,rating_key,source_id,first_playable_at,updated_at,closed) VALUES('p',?,1,?,?,0)`, key, now, now)
				exec(`INSERT INTO availability_releases(id,rating_key,source_id,generation,payload,title,name,protocol,first_seen,last_seen,first_verified,verified_at,policy,state,reason,next_check,priority,policy_digest)
 VALUES(?,?,1,'g','{}','Film','Film','torrent',?,?,?,?,'p','verified','Cached by a configured debrid provider',0,0,'')`, film.name, key, now, now, now, now)
			}
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			d := store.DialectOf(db)
			if _, _, err := recheck(d)(ctx, tx, ""); err != nil {
				t.Fatal(err)
			}
			for i, film := range films {
				key := int64(core.MovieKey(int64(i + 1)))
				var visible bool
				var again, marks, due, verified int
				if err := tx.QueryRowContext(ctx, `SELECT `+store.AvailabilityGateVisibleSQL("?")+`,(SELECT COUNT(*) FROM availability_gate WHERE rating_key=? AND policy LIKE 'again:%'),
 (SELECT COUNT(*) FROM catalog_home_release_sources WHERE key=?),(SELECT COUNT(*) FROM availability_releases WHERE rating_key=? AND next_check=0),
 (SELECT COUNT(*) FROM availability_releases WHERE rating_key=? AND state='verified')`, key, "p", key, key, key, key, key).Scan(&visible, &again, &marks, &due, &verified); err != nil {
					t.Fatal(err)
				}
				if !visible || marks != 1 {
					t.Errorf("%s: hidden before it was judged: visible=%v, home copy mark kept=%v", film.name, visible, marks == 1)
				}
				if (again == 1) == film.open || again == 1 && due != 1 {
					t.Errorf("%s: judged again=%v, its copy due=%v, want %v", film.name, again == 1, due == 1, !film.open)
				}
				if name != "publication" && (verified == 1) != film.open {
					t.Errorf("%s: saved cache answer kept=%v, want %v", film.name, verified == 1, film.open)
				}
			}
		})
	}
}

// Some debrid services say only that a torrent is cached, not which files it
// holds. That is not enough for a film in cinemas, and enough for any other.
func TestCacheAnswerWithoutFilesIsRefusedOnlyInCinemas(t *testing.T) {
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	recent, old := now.AddDate(0, 0, -7), now.AddDate(-41, 0, 0)
	for _, film := range []struct {
		name           string
		released, home time.Time
		unread         bool
		refused        bool
	}{
		{name: "in cinemas", released: recent, refused: true},
		{name: "in cinemas, home date ahead", released: recent, home: now.AddDate(0, 0, 20), refused: true},
		{name: "dates never read", released: recent, unread: true},
		{name: "out at home", released: recent, home: now.AddDate(0, 0, -1)},
		{name: "old, no home date", released: old},
		{name: "old, new edition ahead", released: old, home: now.AddDate(0, 5, 0)},
	} {
		title := core.Title{Type: core.TypeMovie, Released: film.released, HomeVideoReleased: film.home,
			HomeReleaseChecked: !film.unread, TheatricalReleaseKnown: !film.unread}
		if got := cachedTorrentRejection(title, core.Release{Name: "Film.2026.1080p"}, nil, nil, now); (got != "") != film.refused {
			t.Errorf("%s: %q, want refused=%v", film.name, got, film.refused)
		}
	}
}

// editionValidator judges by the film's dates alone. With oldRule set it
// refuses as beta 10 did, which took every home date for the first one.
type editionValidator struct {
	publicationValidator
	oldRule bool
	judged  int
}

func (v *editionValidator) FeedCandidate(ctx context.Context, t *core.Title, r core.Release) (core.Release, string, error) {
	v.judged++
	if v.oldRule {
		return r, releasepolicy.PostedBeforeHomeRelease, nil
	}
	return v.publicationValidator.FeedCandidate(ctx, t, r)
}

func (v *editionValidator) FeedEvaluation(context.Context) (core.FeedEvaluation, error) {
	return editionEvaluation{v}, nil
}

type editionEvaluation struct{ v *editionValidator }

func (editionEvaluation) Key() string             { return "same policy" }
func (editionEvaluation) Transient(string) string { return "" }
func (editionEvaluation) Close()                  {}
func (e editionEvaluation) Evaluate(ctx context.Context, t *core.Title, rs []core.Release) ([]core.FeedVerdict, error) {
	out := make([]core.FeedVerdict, len(rs))
	for i, r := range rs {
		_, out[i].Reason, _ = e.v.FeedCandidate(ctx, t, r)
	}
	return out, nil
}

// A copy of an old film that was refused for the date of a new edition is
// playable after the update from what is stored, without another search.
func TestUpdateJudgesARefusedOldFilmAgain(t *testing.T) {
	x := setup(t)
	ctx := t.Context()
	film := x.cat.titles[core.MovieKey(1)]
	film.Year = 1985
	film.Released, film.HomeVideoReleased = time.Date(1985, 6, 1, 0, 0, 0, 0, time.UTC), x.now.AddDate(0, 0, 90)
	film.HomeReleaseChecked, film.TheatricalReleaseKnown = true, true
	x.cat.titles[film.Key] = film
	v := &editionValidator{oldRule: true}
	x.s.d.Validator = v
	copyOf := x.release("web")
	copyOf.PubDate = x.now.AddDate(-1, 0, 0)
	x.f.pages = [][]core.Release{{copyOf}}
	if err := x.s.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	if status, err := x.s.Status(ctx); err != nil || status.Counts["policy"] != 1 {
		t.Fatalf("before the update: %v, %v, want one refused copy", status.Counts, err)
	}

	// The limits read from the dates are part of a stored judgement's key: for
	// the same film it changes when only they do. So a refusal stored by the
	// old rule does not answer for the new one.
	recent := film
	recent.HomeVideoReleased = film.Released.AddDate(0, 4, 0)
	if titleDigest(&recent, film.Released) == titleDigest(&recent, x.now) {
		t.Fatal("the limits are not part of a stored judgement")
	}

	v.oldRule, v.judged = false, 0
	x.f.pages = nil // the feed is read as always and has nothing new
	searches := 0
	x.s.d.Search = func(context.Context, core.SearchRequest) ([]core.Release, error) {
		searches++
		return nil, nil
	}
	x.now = x.now.Add(25 * time.Hour)
	if err := x.s.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	status, err := x.s.Status(ctx)
	if err != nil || status.Counts["verified"] != 1 || status.Counts["policy"] != 0 || v.judged == 0 || searches != 0 {
		t.Fatalf("after the update: %v, judged %d times, %d searches, %v, want one playable copy without a search", status.Counts, v.judged, searches, err)
	}
}

// filmDay is the films' clock: today, because some steps of the update go by the
// database's own clock. A film that comes out in three days must do so on both.
var filmDay = time.Now().UTC().Truncate(24 * time.Hour).Add(18 * time.Hour)

// filmFixture is a film in cinemas for 25 days with saved Usenet copies that are
// judged by the film rule.
func filmFixture(t *testing.T, names ...string) (*fixture, core.RatingKey) {
	t.Helper()
	x := setup(t)
	x.now = filmDay
	x.c.Availability.Verify = false
	x.c.Availability.CatchUp = false
	key := core.MovieKey(1)
	film := core.Title{Key: key, Type: core.TypeMovie, Title: "Harbor Lights", Year: 2026, Released: x.now.AddDate(0, 0, -25), CinemaReleased: x.now.AddDate(0, 0, -25),
		HomeVideoReleased: x.now.AddDate(0, 0, 14), HomeReleased: x.now.AddDate(0, 0, 14), HomeReleaseChecked: true, TheatricalReleaseKnown: true}
	x.cat.titles = map[core.RatingKey]core.Title{key: film}
	x.s.d.Validator = &filmValidator{fakeValidator: x.v}
	for i, name := range names {
		r := core.Release{ID: name, Name: name, Indexer: "Fake", NZBURL: "https://secret.invalid/" + name, PubDate: x.now.AddDate(0, 0, -8).Add(time.Duration(i) * time.Minute)}
		if err := x.s.remember(t.Context(), x.f.sources[0], film, r, x.s.policy()); err != nil {
			t.Fatal(err)
		}
	}
	return x, key
}

// filmValidator judges by the film rule, all copies of a call together.
type filmValidator struct{ *fakeValidator }

func (v *filmValidator) FeedCandidate(ctx context.Context, t *core.Title, r core.Release) (core.Release, string, error) {
	out, err := filmEvaluation{}.Evaluate(ctx, t, []core.Release{r})
	return r, out[0].Reason, err
}

func (v *filmValidator) FeedEvaluation(context.Context) (core.FeedEvaluation, error) {
	return filmEvaluation{}, nil
}

type filmEvaluation struct{}

func (filmEvaluation) Key() string             { return "films" }
func (filmEvaluation) Transient(string) string { return "" }
func (filmEvaluation) Close()                  {}
func (filmEvaluation) Evaluate(_ context.Context, t *core.Title, rs []core.Release) ([]core.FeedVerdict, error) {
	copies := make([]releasepolicy.FilmCopy, len(rs))
	for i, r := range rs {
		copies[i] = releasepolicy.FilmCopy{Release: r, Posted: releasepolicy.PostedAt(r)}
	}
	out := make([]core.FeedVerdict, len(rs))
	if t.Type != core.TypeMovie {
		return out, nil
	}
	for i, j := range releasepolicy.DefaultFilmRule.Judge(t, copies, filmDay).Copies {
		switch {
		case j.Use == releasepolicy.CopyDoubted:
			out[i] = core.FeedVerdict{Reason: releasepolicy.PostedBeforeHomeRelease, Volatile: true}
		case !j.Use.Shows():
			out[i] = core.FeedVerdict{Reason: "title mismatch"}
		}
	}
	return out, nil
}

func (x *fixture) filmShown(t *testing.T, key core.RatingKey) bool {
	t.Helper()
	x.s.clearVisibility()
	return len(x.s.FilterDiscoveryCurrent(t.Context(), []core.Title{x.cat.titles[key]})) == 1
}

// A film with a real copy shows in the cycle that finds it, although the day's
// checks are spent. Its copies are checked at once, three at most in one go. Without
// an answer it shows; only when every real copy is missing it doesn't.
func TestFilmWithARealCopyDoesNotWaitForTheDailyChecks(t *testing.T) {
	copies := []string{"Harbor.Lights.2026.HC.1080p.WEB-DL.H.264-GRPA", "Harbor.Lights.2026.HC.1080p.WEBRip-GRPB", "harbor.lights.2026.hc.720p.web.h264-grpc",
		"harbor.lights.2026.hc.web.h264-grpd", "Harbor.Lights.2026.HC.1080p.WEBRip.HEVC-GRPE"}
	for _, tc := range []struct {
		name    string
		copies  []string
		failure error
		checks  int // the owner's allowance
		calls   int
		shown   bool
	}{
		{"the first copy is there", copies, nil, 20, 1, true},
		{"no answer", copies, context.DeadlineExceeded, 20, 1, true},
		{"every copy is missing", copies, core.ErrCopyGone, 20, realCopyChecks, false},
		{"the owner wants no checks", copies, core.ErrCopyGone, 0, 0, true},
		{"only a doubted copy", []string{"harbor.lights.2026.web.h264-grpd"}, nil, 20, 0, false},
		{"another film", []string{"Cold Lantern (2024) 720p WEBRip x264 -GRPG", "Harbor.Lights.The.Voyage.2024.1080p.WEBRip-GRPF"}, nil, 20, 0, false},
		{"only a filmed screen", []string{"Harbor.Lights.2026.1080p.CAM.x264-GRPK"}, nil, 20, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x, key := filmFixture(t, tc.copies...)
			x.c.Availability.Checks = tc.checks
			if tc.checks > 0 {
				if _, err := x.s.db.ExecContext(t.Context(), `INSERT INTO availability_budget(day,resource,used) VALUES(?,'checks',?)`, x.now.Format(time.DateOnly), tc.checks); err != nil {
					t.Fatal(err)
				}
			}
			x.v.failure = tc.failure
			if x.filmShown(t, key) {
				t.Fatal("shown before anything was judged")
			}
			if err := x.s.Cycle(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := x.filmShown(t, key); got != tc.shown || x.v.calls != tc.calls {
				t.Fatalf("shown=%v after %d checks, want %v after %d", got, x.v.calls, tc.shown, tc.calls)
			}
		})
	}
}

// A film that was shown before a check goes again when every real copy turns out to
// be missing, and not before.
func TestFilmGoesWhenEveryCopyIsMissing(t *testing.T) {
	x, key := filmFixture(t, "Harbor.Lights.2026.HC.1080p.WEB-DL.H.264-GRPA", "Harbor.Lights.2026.HC.1080p.WEBRip-GRPB")
	x.v.failure = context.DeadlineExceeded
	if err := x.s.Cycle(t.Context()); err != nil || !x.filmShown(t, key) {
		t.Fatalf("not shown without an answer: %v", err)
	}
	x.v.failure = core.ErrCopyGone
	missing := func() (n int) {
		if err := x.s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM availability_releases WHERE state='unavailable'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for step := 0; step < 48 && missing() < 2; step++ {
		if !x.filmShown(t, key) {
			t.Fatalf("hidden with %d of 2 copies missing", missing())
		}
		x.now = x.now.Add(2 * time.Hour)
		if err := x.s.Cycle(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if x.filmShown(t, key) {
		t.Fatal("still shown although every copy is missing")
	}
}

// A server that has refused the copies for their date asks again after the update,
// from what it has saved and each copy once.
func TestOldRefusalsAreAskedAgainOnce(t *testing.T) {
	x, key := filmFixture(t, "Harbor.Lights.2026.HC.1080p.WEB-DL.H.264-GRPA", "harbor.lights.2026.web.h264-grpd")
	if _, err := x.s.db.ExecContext(t.Context(), `UPDATE availability_releases SET state='policy',reason=?,next_check=?`,
		releasepolicy.PostedBeforeHomeRelease, x.now.Add(20*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	searches := 0
	x.s.d.Search = func(context.Context, core.SearchRequest) ([]core.Release, error) { searches++; return nil, nil }
	if err := x.s.Cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !x.filmShown(t, key) || searches != 0 {
		t.Fatalf("shown=%v after %d searches, want it shown from what is saved", x.filmShown(t, key), searches)
	}
	var due int64
	if err := x.s.db.QueryRowContext(t.Context(), `SELECT next_check FROM availability_releases WHERE id='harbor.lights.2026.web.h264-grpd'`).Scan(&due); err != nil {
		t.Fatal(err)
	}
	if want := x.now.Add(24 * time.Hour).Unix(); due != want {
		t.Fatalf("the doubted copy is due at %d, want a day later at %d", due, want)
	}
	if err := x.s.Cycle(t.Context()); err != nil || !x.s.refusalsAsked {
		t.Fatalf("still asking for old refusals: %v", err)
	}
}

// Both rechecks of an update can meet a film that was judged again and opened in
// between. The second leaves it, and an older server still shows what is marked.
func TestUpdateStepsMeetAFilmThatWasOpenedBetween(t *testing.T) {
	ctx, db := t.Context(), store.OpenTest(t)
	key, now := int64(core.MovieKey(1)), time.Now().Unix()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO catalog_titles(key,type,title,released_ts) VALUES(?,'movie','Film',?)`, key, now-7*86400)
	exec(`INSERT INTO catalog_home_release(key,checked,theatrical) VALUES(?,1,1)`, key)
	exec(`INSERT INTO availability_releases(id,rating_key,source_id,generation,payload,title,name,protocol,first_seen,last_seen,first_verified,verified_at,policy,state,reason,next_check,priority,policy_digest)
 VALUES('a',?,1,'g','{}','Film','Film','torrent',?,?,?,?,'p','verified','Cached by a configured debrid provider',0,0,'')`, key, now, now, now, now)
	open := func() {
		exec(`INSERT INTO availability_gate(policy,rating_key,source_id,first_playable_at,updated_at,closed) VALUES('p',?,1,?,?,0)`, key, now, now)
	}
	open()
	d := store.DialectOf(db)
	for i, step := range []store.BackfillChunk{torrentFileEvidenceChunk(d), moviePublicationChunk(d), moviePublicationChunk(d)} {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := step(ctx, tx, ""); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		var visible bool
		if err := db.QueryRowContext(ctx, "SELECT "+store.AvailabilityGateVisibleSQL("?"), key, "another policy", key).Scan(&visible); err != nil || !visible {
			t.Fatalf("hidden after step %d: %v", i, err)
		}
		if i == 0 {
			open()
		}
	}
}

// A real copy that the owner's profile refuses leaves the mark that the film is out,
// and so does a group that is forgotten.
func TestMarkOfAFilmStays(t *testing.T) {
	x, key := filmFixture(t, "harbor.lights.2026.web.h264-grpd")
	if _, err := insertHomeReleaseSources(t.Context(), x.s.db, []core.RatingKey{key}); err != nil {
		t.Fatal(err)
	}
	if err := x.s.Cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	marked := map[core.RatingKey]bool{}
	if x.s.acceptObservedHomeReleases(t.Context(), []core.RatingKey{key}, marked); !marked[key] {
		t.Error("the mark is gone")
	}
}

// A film whose copies can't be judged now is put off and doesn't hold up the others.
func TestOneFilmThatCantBeJudgedIsPutOff(t *testing.T) {
	x, key := filmFixture(t, "Harbor.Lights.2026.HC.1080p.WEB-DL.H.264-GRPA")
	stuck := x.cat.titles[key]
	stuck.Key, stuck.Title, stuck.Popularity = core.MovieKey(2), "Stuck", 1000
	x.cat.titles[stuck.Key] = stuck
	r := core.Release{ID: "stuck", Name: "Stuck.2026.HC.1080p.WEB-DL.H.264-GRPA", Indexer: "Fake", NZBURL: "https://secret.invalid/stuck", PubDate: x.now.AddDate(0, 0, -8)}
	if err := x.s.remember(t.Context(), x.f.sources[0], stuck, r, x.s.policy()); err != nil {
		t.Fatal(err)
	}
	x.s.d.Validator = &stuckValidator{filmValidator{fakeValidator: x.v}}
	if err := x.s.Cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !x.filmShown(t, key) || x.filmShown(t, stuck.Key) {
		t.Fatalf("shown=%v, the one that can't be judged=%v", x.filmShown(t, key), x.filmShown(t, stuck.Key))
	}
}

type stuckValidator struct{ filmValidator }

func (v *stuckValidator) FeedCandidate(ctx context.Context, t *core.Title, r core.Release) (core.Release, string, error) {
	if t.Title == "Stuck" {
		return r, "", context.DeadlineExceeded
	}
	return v.filmValidator.FeedCandidate(ctx, t, r)
}

// A film whose only copies fit another of its name as well stays: that says only that
// nobody knows.
func TestFilmWithOnlyANamesakesCopiesStaysAfterTheUpdate(t *testing.T) {
	x, key := filmFixture(t, "Harbor.Lights.2026.1080p.WEB-DL.H.264-GRPA")
	x.s.d.Validator = &namesakeValidator{filmValidator{fakeValidator: x.v}}
	if err := x.s.openGate(t.Context(), reviewedAgain+"old", key, "f", x.now.Unix()); err != nil {
		t.Fatal(err)
	}
	if !x.s.visibleGateKeys(t.Context(), x.s.currentGatePolicy(), []core.RatingKey{key})[key] {
		t.Fatal("hidden before it was judged")
	}
	if _, err := x.s.reviewCarriedGates(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !x.s.visibleGateKeys(t.Context(), x.s.currentGatePolicy(), []core.RatingKey{key})[key] {
		t.Fatal("hidden for a name that two films share")
	}
}

type namesakeValidator struct{ filmValidator }

func (v *namesakeValidator) FeedEvaluation(context.Context) (core.FeedEvaluation, error) {
	return namesakeEvaluation{}, nil
}

type namesakeEvaluation struct{ filmEvaluation }

func (namesakeEvaluation) Evaluate(_ context.Context, _ *core.Title, rs []core.Release) ([]core.FeedVerdict, error) {
	out := make([]core.FeedVerdict, len(rs))
	for i := range out {
		out[i] = core.FeedVerdict{Reason: releasepolicy.SharedFilmName, Volatile: true}
	}
	return out, nil
}

// An update judges every open film once by the present rule, from whatever version it
// comes. What a household sees goes only when every copy was recorded in a cinema or is
// from the film's first two weeks there.
func TestUpdateJudgesEveryOpenFilmOnce(t *testing.T) {
	day := func(n float64) time.Time {
		return filmDay.Add(-time.Duration(n * 24 * float64(time.Hour)))
	}
	type film struct {
		name    string
		started float64
		home    int                // days from now, 0 = none
		copies  map[string]float64 // days ago, 0 = nobody knows
		profile bool               // the owner's profile refuses the copies
		played  bool
		stays   bool
	}
	films := []film{
		{name: "a filmed screen from day 2", started: 44, copies: map[string]float64{"Harbor.Lights.2026.1080p.WEB.H264-AAA": 42}},
		{name: "the same, played by somebody", started: 44, copies: map[string]float64{"Harbor.Lights.2026.1080p.WEB.H264-AAA": 42}, played: true, stays: true},
		{name: "recorded in a cinema", started: 44, copies: map[string]float64{"Harbor.Lights.2026.1080p.CAM.H264-AAA": 3}},
		{name: "a name that can't be placed", started: 44, copies: map[string]float64{"Cold.Lantern.2024.1080p.WEB.H264-AAA": 3}, stays: true},
		{name: "one lone later copy", started: 34, home: 20, copies: map[string]float64{"Harbor.Lights.2026.1080p.WEB.H264-AAA": 13}, stays: true},
		{name: "a later copy beside a filmed screen", started: 34, home: 20, copies: map[string]float64{"Harbor.Lights.2026.1080p.WEB.H264-AAA": 13, "Harbor.Lights.2026.720p.CAM-BBB": 30}, stays: true},
		{name: "no time, before day 60", started: 44, home: 20, copies: map[string]float64{"Harbor.Lights.2026.1080p.WEB.H264-AAA": 0}, stays: true},
		{name: "no time, after day 60", started: 64, home: 20, copies: map[string]float64{"Harbor.Lights.2026.1080p.WEB.H264-AAA": 0}, stays: true},
		{name: "refused by the profile", started: 34, home: 20, copies: map[string]float64{"Harbor.Lights.2026.1080p.HC.WEB.H264-AAA": 3}, profile: true, stays: true},
		{name: "no copy known", started: 44, stays: true},
		{name: "out at home", started: 44, home: -1, copies: map[string]float64{"Harbor.Lights.2026.1080p.WEB.H264-AAA": 42}, stays: true},
		{name: "past the window, a filmed screen", started: 90, home: 20, copies: map[string]float64{"Harbor.Lights.2026.1080p.WEB.H264-AAA": 88}},
	}
	for _, from := range []string{"beta 11", "0.4.1"} {
		t.Run(from, func(t *testing.T) {
			x, _ := filmFixture(t)
			x.now = day(0)
			ctx := t.Context()
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := x.s.db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`CREATE TABLE IF NOT EXISTS state_watch(user_id BIGINT,rating_key BIGINT,view_offset_ns BIGINT,view_count BIGINT)`)
			policy := "older settings"
			if from != "0.4.1" {
				policy = x.s.currentGatePolicy() // the settings are the same, and the update's own step has run
			}
			refused := map[string]bool{}
			for i, f := range films {
				key := core.MovieKey(int64(i + 1))
				title := core.Title{Key: key, Type: core.TypeMovie, Title: "Harbor Lights", Year: 2026, Released: day(f.started), CinemaReleased: day(f.started), HomeReleaseChecked: true, TheatricalReleaseKnown: true}
				exec(`INSERT INTO catalog_titles(key,type,title,released_ts,year) VALUES(?,'movie','Harbor Lights',?,2026)`, int64(key), title.Released.Unix())
				exec(`INSERT INTO catalog_home_release(key,checked,theatrical) VALUES(?,1,1)`, int64(key))
				if f.home != 0 {
					title.HomeVideoReleased = x.now.AddDate(0, 0, f.home)
					exec(`INSERT INTO catalog_home_release_dates(key,country,kind,released_ts) VALUES(?,'US',4,?)`, int64(key), title.HomeVideoReleased.Unix())
				}
				x.cat.titles[key] = title
				for name, ago := range f.copies {
					r := core.Release{ID: f.name + name, Name: name, Indexer: "Fake", NZBURL: "https://secret.invalid/" + name}
					if ago != 0 {
						r.PubDate = day(ago)
					}
					refused[r.ID] = f.profile
					if err := x.s.remember(ctx, x.f.sources[0], title, r, x.s.policy()); err != nil {
						t.Fatal(err)
					}
				}
				if f.played {
					exec(`INSERT INTO state_watch(user_id,rating_key,view_offset_ns,view_count) VALUES(1,?,5,0)`, int64(key))
				}
				exec(`INSERT INTO availability_gate(policy,rating_key,source_id,first_playable_at,updated_at,closed) VALUES(?,?,'f',1,1,0)`, policy, int64(key))
			}
			x.s.d.Validator = &profileValidator{filmValidator{fakeValidator: x.v}, refused}
			x.v.failure = core.ErrBudgetExhausted
			visible := func(i int) bool {
				key := core.MovieKey(int64(i + 1))
				return x.s.visibleGateKeys(ctx, x.s.currentGatePolicy(), []core.RatingKey{key})[key]
			}
			for i, f := range films {
				if !visible(i) {
					t.Fatalf("%s: hidden before the update", f.name)
				}
			}
			for range 4 {
				if err := x.s.Cycle(ctx); err != nil {
					t.Fatal(err)
				}
			}
			check := func(when string) {
				t.Helper()
				for i, f := range films {
					if visible(i) != f.stays {
						t.Errorf("%s: %s: visible=%v, want %v", when, f.name, visible(i), f.stays)
					}
				}
			}
			check("after the update")
			var left int
			if err := x.s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM availability_gate WHERE policy LIKE 'again:%'`).Scan(&left); err != nil || left != 0 {
				t.Errorf("%d films are still marked: %v", left, err)
			}
			// The reviews of carried openings that follow keep to it, and so does a
			// second start.
			x.s.filmsRejudged, x.s.carryReview = false, gateCarryReview{}
			x.now = x.now.Add(2 * time.Hour)
			for range 3 {
				if err := x.s.Cycle(ctx); err != nil {
					t.Fatal(err)
				}
			}
			for i := range films {
				if films[i].profile && from == "0.4.1" {
					films[i].stays = false // settings that changed judge as always
				}
			}
			check("later")
			if err := x.s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM availability_gate WHERE policy LIKE 'again:%'`).Scan(&left); err != nil || left != 0 || !x.s.filmsRejudged {
				t.Errorf("the second start marks %d films again: %v", left, err)
			}
		})
	}
}

type profileValidator struct {
	filmValidator
	refused map[string]bool
}

func (v *profileValidator) FeedEvaluation(context.Context) (core.FeedEvaluation, error) {
	return profileEvaluation{refused: v.refused}, nil
}

type profileEvaluation struct {
	filmEvaluation
	refused map[string]bool
}

func (e profileEvaluation) Evaluate(ctx context.Context, t *core.Title, rs []core.Release) ([]core.FeedVerdict, error) {
	out, err := e.filmEvaluation.Evaluate(ctx, t, rs)
	for i, r := range rs {
		if e.refused[r.ID] {
			out[i] = core.FeedVerdict{Reason: "resolution not allowed"}
		}
	}
	return out, err
}

// Once a film is out for long it doesn't go because the one copy that is saved is dead.
func TestFilmOutForLongStaysWithoutACopy(t *testing.T) {
	for _, tc := range []struct {
		started int
		stays   bool
	}{{25, false}, {59, false}, {90, true}} {
		x, key := filmFixture(t, "Harbor.Lights.2026.HC.1080p.WEB-DL.H.264-GRPA")
		x.c.Availability.MovieEvidenceDays = 120
		film := x.cat.titles[key]
		film.Released, film.CinemaReleased = x.now.AddDate(0, 0, -tc.started), x.now.AddDate(0, 0, -tc.started)
		x.cat.titles[key] = film
		gp := x.s.currentGatePolicy()
		if err := x.s.openGate(t.Context(), gp, key, searchEvidenceSource, x.now.Unix()); err != nil {
			t.Fatal(err)
		}
		x.v.failure = core.ErrCopyGone
		for range 3 {
			if err := x.s.Cycle(t.Context()); err != nil {
				t.Fatal(err)
			}
			x.now = x.now.Add(2 * time.Hour)
		}
		if x.v.calls == 0 {
			t.Fatal("the copy was never checked")
		}
		if got := x.s.visibleGateKeys(t.Context(), gp, []core.RatingKey{key})[key]; got != tc.stays {
			t.Errorf("day %d: shown=%v, want %v", tc.started, got, tc.stays)
		}
	}
}

// What is shown stays when another film of its name comes out at home later.
func TestShownFilmStaysWhenANamesakeComesOut(t *testing.T) {
	x, key := filmFixture(t, "Harbor.Lights.2026.HC.1080p.WEB-DL.H.264-GRPA")
	if err := x.s.Cycle(t.Context()); err != nil || !x.filmShown(t, key) {
		t.Fatalf("not shown: %v", err)
	}
	x.s.d.Validator = &namesakeValidator{filmValidator{fakeValidator: x.v}}
	for range 5 {
		x.now = x.now.Add(25 * time.Hour)
		if err := x.s.Cycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		if !x.filmShown(t, key) {
			t.Fatal("hidden for another film's date")
		}
	}
}

// Films that are hidden with a copy are asked about first after a start, forty a
// cycle where that takes long, the best known before others, and show as soon as the
// answer says so.
func TestHiddenFilmsAreAskedAboutFirst(t *testing.T) {
	x, first := filmFixture(t)
	x.s.filmReviewFor = 0
	cat := &newDates{fakeCatalog: x.cat, home: x.now}
	x.s.d.Catalog = cat
	for i := range 100 {
		film := x.cat.titles[first]
		film.Key, film.Title, film.Popularity = core.MovieKey(int64(i+1)), "Harbor Lights", float64(i)
		x.cat.titles[film.Key] = film
		name := "Harbor.Lights.2026.1080p.WEB.H264-GRPA"
		r := core.Release{ID: name + film.Key.String(), Name: name, Indexer: "Fake", NZBURL: "https://secret.invalid/" + film.Key.String(), PubDate: x.now.AddDate(0, 0, -1)}
		if err := x.s.remember(t.Context(), x.f.sources[0], film, r, x.s.policy()); err != nil {
			t.Fatal(err)
		}
	}
	for cycle, want := range []int{40, 80, 100, 100} {
		if err := x.s.Cycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		if len(cat.asked) != want {
			t.Fatalf("%d films asked about after cycle %d, want %d", len(cat.asked), cycle+1, want)
		}
		x.now = x.now.Add(time.Minute)
	}
	if cat.asked[0] != core.MovieKey(100) || cat.asked[39] != core.MovieKey(61) {
		t.Errorf("asked first about %v ... %v", cat.asked[0], cat.asked[39])
	}
	if !x.filmShown(t, core.MovieKey(100)) || !x.filmShown(t, core.MovieKey(1)) {
		t.Error("a film that is out isn't shown after the answer")
	}
}

type newDates struct {
	*fakeCatalog
	home   time.Time
	asked  []core.RatingKey
	silent int  // how many answers don't come
	late   bool // they are waited for
}

func (c *newDates) ReadReleaseDates(_ context.Context, key core.RatingKey) (*core.Title, error) {
	c.asked = append(c.asked, key)
	if c.silent > 0 {
		c.silent--
		film := c.titles[key]
		if c.late {
			return &film, errors.Join(catalog.ErrReleaseDatesUnanswered, context.DeadlineExceeded)
		}
		return &film, catalog.ErrReleaseDatesUnanswered
	}
	film := c.titles[key]
	film.HomeVideoReleased, film.HomeReleased = c.home, c.home
	c.titles[key] = film
	return &film, nil
}

// hiddenFilms saves a copy for each of n films that nothing shows yet.
func (x *fixture) hiddenFilms(t *testing.T, like core.RatingKey, n int, name string) {
	t.Helper()
	for i := range n {
		film := x.cat.titles[like]
		film.Key, film.Popularity = core.MovieKey(int64(i+1)), 1000+float64(i)
		x.cat.titles[film.Key] = film
		r := core.Release{ID: name + film.Key.String(), Name: name, Indexer: "Fake", NZBURL: "https://secret.invalid/" + film.Key.String(), PubDate: x.now.AddDate(0, 0, -1)}
		if err := x.s.remember(t.Context(), x.f.sources[0], film, r, x.s.policy()); err != nil {
			t.Fatal(err)
		}
	}
}

// Films that wait to be judged take no place from what is checked. An episode behind
// three hundred of them is checked in the first cycle.
func TestHiddenFilmsDoNotHoldUpEpisodes(t *testing.T) {
	x, first := filmFixture(t)
	x.hiddenFilms(t, first, 300, "Harbor.Lights.2026.1080p.WEB.H264-GRPA")
	episode := core.Title{Key: core.EpisodeKey(7, 1, 2), Type: core.TypeEpisode, ShowKey: core.ShowKey(7), ShowTitle: "Harbor Watch", Title: "Two", Season: 1, Episode: 2, Released: x.now.Add(-time.Hour), Popularity: 1}
	x.cat.titles[episode.Key] = episode
	r := core.Release{ID: "episode", Name: "Harbor.Watch.S01E02.1080p.WEB.H264-GRPA", Indexer: "Fake", NZBURL: "https://secret.invalid/episode"}
	if err := x.s.remember(t.Context(), x.f.sources[0], episode, r, x.s.policy()); err != nil {
		t.Fatal(err)
	}
	if err := x.s.Cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !x.s.isGateOpen(t.Context(), x.s.currentGatePolicy(), episode.Key) {
		t.Fatal("the episode waits behind the films")
	}
}

// Without an answer from TMDB a film is asked about again within the hour, not a day
// later.
func TestFilmsWithoutAnAnswerAreAskedAgainSoon(t *testing.T) {
	x, first := filmFixture(t)
	cat := &newDates{fakeCatalog: x.cat, home: x.now, silent: 50}
	x.s.d.Catalog = cat
	x.hiddenFilms(t, first, 60, "Harbor.Lights.2026.1080p.WEB.H264-GRPA")
	for range 3 {
		if err := x.s.Cycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		x.now = x.now.Add(time.Minute)
	}
	shown := func() (n int) {
		for i := range 60 {
			if x.filmShown(t, core.MovieKey(int64(i+1))) {
				n++
			}
		}
		return n
	}
	if got := shown(); got != 10 {
		t.Fatalf("%d films shown after the first answers, want 10", got)
	}
	x.now = x.now.Add(catalog.ReleaseDatesRetry)
	for range 3 {
		if err := x.s.Cycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		x.now = x.now.Add(time.Minute)
	}
	if got := shown(); got != 60 {
		t.Fatalf("%d films shown an hour later, want all 60", got)
	}
}

// When the owner allows what the settings refused, hidden films are judged again at
// once, also while others are being reviewed.
func TestChangedSettingsJudgeHiddenFilmsAgain(t *testing.T) {
	x, first := filmFixture(t)
	x.hiddenFilms(t, first, 60, "Harbor.Lights.2026.HC.1080p.WEB-DL.H.264-GRPA")
	refused := map[string]bool{}
	for i := range 60 {
		refused["Harbor.Lights.2026.HC.1080p.WEB-DL.H.264-GRPA"+core.MovieKey(int64(i+1)).String()] = true
	}
	x.s.d.Validator = &profileValidator{filmValidator{fakeValidator: x.v}, refused}
	for range 3 {
		if err := x.s.Cycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		x.now = x.now.Add(time.Minute)
	}
	if x.filmShown(t, first) {
		t.Fatal("shown although the settings refuse it")
	}
	clear(refused)
	x.c.Resolver.HardSubtitles = "allow-changed" // any change of the settings
	for range 6 {
		if err := x.s.Cycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		x.now = x.now.Add(time.Minute)
	}
	for i := range 60 {
		if key := core.MovieKey(int64(i + 1)); !x.filmShown(t, key) {
			t.Fatalf("film %d still hidden after the change", i+1)
		}
	}
}

// Two answers waited for in vain are enough in one cycle. Films behind them that have a
// real copy don't wait for a provider that hangs.
func TestHangingProviderHoldsUpNoRealCopy(t *testing.T) {
	x, first := filmFixture(t)
	cat := &newDates{fakeCatalog: x.cat, home: x.now, silent: 1000, late: true}
	x.s.d.Catalog = cat
	x.hiddenFilms(t, first, 60, "Harbor.Lights.2026.1080p.WEB.H264-GRPA")
	real := x.cat.titles[first]
	real.Key, real.Popularity = core.MovieKey(500), 1
	x.cat.titles[real.Key] = real
	r := core.Release{ID: "real", Name: "Harbor.Lights.2026.HC.1080p.WEB-DL.H.264-GRPB", Indexer: "Fake", NZBURL: "https://secret.invalid/real", PubDate: x.now.AddDate(0, 0, -1)}
	if err := x.s.remember(t.Context(), x.f.sources[0], real, r, x.s.policy()); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := x.s.Cycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		x.now = x.now.Add(time.Minute)
	}
	if len(cat.asked) != 4 || !x.filmShown(t, real.Key) {
		t.Errorf("asked %d times in two cycles, want 4; the film with a real copy is shown=%v", len(cat.asked), x.filmShown(t, real.Key))
	}
}

// digitalFilm is a film in a library that shows films when they are out at home, with
// saved copies posted so many days after its cinema start 36 days ago.
func digitalFilm(t *testing.T, home int, copies map[string]int) (*fixture, core.RatingKey) {
	t.Helper()
	x, key := filmFixture(t)
	x.c.Availability.Mode, x.c.Availability.MovieMode, x.c.Catalog.ReleaseMode = config.ModeDigital, config.ModeDigital, config.ModeDigital
	c, err := catalog.New(x.s.db, nil, x.c.Catalog, nil, catalog.WithNow(func() time.Time { return x.now }))
	if err != nil {
		t.Fatal(err)
	}
	x.s.d.Catalog = c
	film := x.cat.titles[key]
	film.Released = x.now.AddDate(0, 0, -36)
	if err := c.UpsertTitle(t.Context(), film, true); err != nil {
		t.Fatal(err)
	}
	day := x.now.AddDate(0, 0, home).Unix()
	x.exec(t, `INSERT INTO catalog_home_release(key,checked,theatrical,earliest_ts) VALUES(?,1,1,?)`, int64(key), day)
	x.exec(t, `INSERT INTO catalog_home_release_dates(key,country,kind,released_ts) VALUES(?,'US',4,?),(?,'US',3,?)`, int64(key), day, int64(key), film.Released.Unix())
	for name, posted := range copies {
		r := core.Release{ID: name, Name: name, Indexer: "Fake", NZBURL: "https://secret.invalid/" + name, PubDate: film.Released.AddDate(0, 0, posted)}
		if err := x.s.remember(t.Context(), x.f.sources[0], film, r, x.s.policy()); err != nil {
			t.Fatal(err)
		}
	}
	x.exec(t, `UPDATE availability_releases SET next_check=?`, x.now.AddDate(0, 0, 5).Unix())
	return x, key
}

func (x *fixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := x.s.db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func (x *fixture) digitalFilmShown(t *testing.T, key core.RatingKey) bool {
	t.Helper()
	x.s.clearVisibility()
	film, err := x.s.d.Catalog.CachedTitle(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	return len(x.s.FilterDiscoveryCurrent(t.Context(), []core.Title{*film})) == 1
}

const (
	screenNamedWeb = "Harbor.Lights.2026.1080p.WEB.H.264-GRPA"
	serviceCopy    = "Harbor.Lights.2026.1080p.AMZN.WEBRip.HEVC.10bit.AAC-GRPC"
	realHomeCopy   = "Harbor.Lights.2026.1080p.AMZN.WEB-DL.DDP5.1.H.264-GRPB"
)

// An update showed a film two days before its home release because one of its saved
// copies, posted in its first week in cinemas, was named WEB. The update marks nothing
// itself: the review judges the saved copies, and a real one still shows the film.
func TestUpdateMarksNoFilmByTheNameOfACopy(t *testing.T) {
	for name, tc := range map[string]struct {
		copies map[string]int
		shown  bool
	}{
		"a filmed screen named WEB": {copies: map[string]int{screenNamedWeb: 5}},
		"a real copy as well":       {copies: map[string]int{screenNamedWeb: 5, realHomeCopy: 32}, shown: true},
	} {
		t.Run(name, func(t *testing.T) {
			// Far ahead: the step goes by the database's clock, not by the test's.
			x, key := digitalFilm(t, 36500, tc.copies)
			tx, err := x.s.db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, done, err := homeReleaseSourcesChunk(store.DialectOf(x.s.db))(t.Context(), tx, ""); err != nil || !done {
				t.Fatal(done, err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if x.digitalFilmShown(t, key) {
				t.Fatal("shown before a copy was judged")
			}
			if err := x.s.Cycle(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := x.digitalFilmShown(t, key); got != tc.shown {
				t.Fatalf("shown=%v, want %v", got, tc.shown)
			}
		})
	}
}

// Earlier versions marked films by the name of a copy. Such a mark is judged once.
func TestMarksOfEarlierVersionsAreJudged(t *testing.T) {
	for name, tc := range map[string]struct {
		home   int
		copies map[string]int
		change string
		shown  bool
	}{
		"a filmed screen named WEB": {home: 2, copies: map[string]int{screenNamedWeb: 5}},
		"one that can be real":      {home: 2, copies: map[string]int{screenNamedWeb: 5, realHomeCopy: 32}, shown: true},
		"its copies are forgotten":  {home: 2, shown: true},
		"played":                    {home: 2, copies: map[string]int{screenNamedWeb: 5}, change: `UPDATE availability_releases SET reason='` + playbackEvidenceReason + `'`, shown: true},
		"out at home":               {home: -1, copies: map[string]int{screenNamedWeb: 5}, shown: true},
	} {
		t.Run(name, func(t *testing.T) {
			x, key := digitalFilm(t, tc.home, tc.copies)
			x.exec(t, `INSERT INTO catalog_home_release_sources(key) VALUES(?)`, int64(key))
			if tc.change != "" {
				x.exec(t, tc.change)
			}
			revision := func() (n int) {
				t.Helper()
				if err := x.s.db.QueryRowContext(t.Context(), `SELECT visibility FROM catalog_section_hub_revision WHERE media='movie'`).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			before := revision()
			for range 3 {
				if err := x.s.Cycle(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if got := x.digitalFilmShown(t, key); got != tc.shown || !x.s.marks.judged {
				t.Fatalf("shown=%v, want %v; all judged=%v", got, tc.shown, x.s.marks.judged)
			}
			if (revision() == before) != tc.shown {
				t.Error("stored pages of other servers don't notice")
			}
		})
	}
}

// lateDates is a catalogue whose dates are read when somebody asks for them.
type lateDates struct {
	*catalog.Catalog
	silent, hangs bool
	asked         int
	dated         core.Title
}

func (c *lateDates) ReadReleaseDates(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	c.asked++
	if c.silent {
		t, _ := c.CachedTitle(ctx, key)
		if c.hangs {
			return t, errors.Join(catalog.ErrReleaseDatesUnanswered, context.DeadlineExceeded)
		}
		return t, catalog.ErrReleaseDatesUnanswered
	}
	return &c.dated, nil
}

// The dates of a marked film are asked for, and without an answer an hour later again:
// without them nothing says when it came out.
func TestMarkedFilmIsJudgedByItsDates(t *testing.T) {
	x, key := digitalFilm(t, 2, map[string]int{screenNamedWeb: 5})
	x.exec(t, `INSERT INTO catalog_home_release_sources(key) VALUES(?)`, int64(key))
	x.exec(t, `UPDATE catalog_home_release SET checked=0`)
	c := &lateDates{Catalog: x.s.d.Catalog.(*catalog.Catalog), dated: x.cat.titles[key]}
	x.s.d.Catalog = c
	for _, want := range []struct {
		later  time.Duration
		answer bool
		asked  int
		marked bool
	}{{asked: 1, marked: true}, {later: 59 * time.Minute, answer: true, asked: 1, marked: true}, {later: time.Minute, answer: true, asked: 2}} {
		x.now, c.silent = x.now.Add(want.later), !want.answer
		for range 3 {
			if err := x.s.judgeMarksAgain(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		marked := map[core.RatingKey]bool{}
		x.s.acceptObservedHomeReleases(t.Context(), []core.RatingKey{key}, marked)
		if marked[key] != want.marked || c.asked != want.asked || x.s.marks.judged == want.marked {
			t.Fatalf("after %v: marked=%v, asked %d times, all judged=%v, want %+v", want.later, marked[key], c.asked, x.s.marks.judged, want)
		}
	}
}

// A provider that never answers is asked a limited number of times, also over restarts,
// and only once in an hour when it hangs. A film with read dates doesn't wait for it.
func TestMarksDontAskForEver(t *testing.T) {
	for _, hangs := range []bool{false, true} {
		x, key := digitalFilm(t, 2, map[string]int{screenNamedWeb: 5})
		c := x.s.d.Catalog.(*catalog.Catalog)
		dated := core.MovieKey(9)
		for _, other := range []core.RatingKey{core.MovieKey(2), core.MovieKey(3), dated} {
			film := x.cat.titles[key]
			film.Key, film.IDs, film.Released = other, core.IDs{TMDB: int64(other - core.MovieKey(0))}, x.now.AddDate(0, 0, -36)
			if err := c.UpsertTitle(t.Context(), film, true); err != nil {
				t.Fatal(err)
			}
			r := core.Release{ID: other.String(), Name: screenNamedWeb, Indexer: "Fake", NZBURL: "https://secret.invalid/a", PubDate: film.Released.AddDate(0, 0, 5)}
			if err := x.s.remember(t.Context(), x.f.sources[0], film, r, x.s.policy()); err != nil {
				t.Fatal(err)
			}
			x.exec(t, `INSERT INTO catalog_home_release_sources(key) VALUES(?)`, int64(other))
		}
		x.exec(t, `INSERT INTO catalog_home_release(key,checked,theatrical,earliest_ts) VALUES(?,1,1,?)`, int64(dated), x.now.AddDate(0, 0, 2).Unix())
		x.exec(t, `INSERT INTO catalog_home_release_dates(key,country,kind,released_ts) VALUES(?,'US',3,?)`, int64(dated), x.now.AddDate(0, 0, -36).Unix())
		silent := &lateDates{Catalog: c, silent: true, hangs: hangs}
		x.s.d.Catalog = silent
		for hour := range 3 * markRounds {
			if hour == markRounds/2 {
				x.s.marks = markReview{} // a restart
			}
			for range 3 {
				if err := x.s.judgeMarksAgain(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			x.now = x.now.Add(time.Hour)
		}
		want := 2 * markRounds
		if hangs {
			want = markRounds
		}
		marked := map[core.RatingKey]bool{}
		x.s.acceptObservedHomeReleases(t.Context(), []core.RatingKey{core.MovieKey(2), core.MovieKey(3), dated}, marked)
		if silent.asked != want || !x.s.marks.judged || len(marked) != 2 || marked[dated] {
			t.Errorf("hangs=%v: asked %d times, want %d; all judged=%v, marked %v", hangs, silent.asked, want, x.s.marks.judged, marked)
		}
	}
}

// Each step of the update and each part of the marks reads only the titles it names and
// their copies, without statistics and with those of a small library.
func TestMarkQueriesReadOnlyTheirTitles(t *testing.T) {
	x, _ := digitalFilm(t, 2, nil)
	if store.DialectOf(x.s.db) != store.SQLite {
		t.Skip("reads SQLite's query plan")
	}
	for i := range 50 {
		key := int64(core.MovieKey(int64(i + 2)))
		x.exec(t, `INSERT INTO catalog_titles(key,type,title,released_ts) VALUES(?,'movie','Film',?)`, key, x.now.Unix())
		x.exec(t, `INSERT INTO catalog_home_release(key,checked) VALUES(?,1)`, key)
		x.exec(t, `INSERT INTO catalog_home_release_sources(key) VALUES(?)`, key)
		for j := range 4 {
			x.exec(t, `INSERT INTO availability_releases(id,rating_key,source_id,generation,payload,title,name,protocol,first_seen,last_seen,policy_digest) VALUES(?,?,'f','one','{}','Film','Film','torrent',1,1,'')`, j, key)
		}
	}
	for _, statistics := range []string{`SELECT 1`, `ANALYZE`} {
		x.exec(t, statistics)
		for query, args := range map[string][]any{judgeCopiesSQL(store.SQLite, 2): {1, 2}, markedMoviesSQL(x.now.Unix()): {0, 10}} {
			rows, err := x.s.db.QueryContext(t.Context(), `EXPLAIN QUERY PLAN `+query, args...)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var id, parent, unused int
				var step string
				if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
					t.Fatal(err)
				}
				if strings.HasPrefix(step, "SCAN ") || strings.HasPrefix(step, "SEARCH ") && !strings.Contains(step, "rowid=?") && !strings.Contains(step, "key=?") && !strings.HasPrefix(step, "SEARCH marked ") {
					t.Errorf("after %s: %s", statistics, step)
				}
			}
			if err := rows.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A damaged database can lack the index. The step runs all the same.
	x.exec(t, `DROP INDEX availability_title`)
	x.exec(t, judgeCopiesSQL(store.SQLite, 2), 1, 2)
}

// After an update hundreds of films wait for their judgement. A cycle goes on with them
// for a while instead of taking a few and then resting for a minute.
func TestFilmReviewGoesOnWhileFilmsAreDue(t *testing.T) {
	const films = 3 * filmReviewBatch
	for _, tc := range []struct {
		lasts time.Duration
		want  int
	}{{time.Hour, films}, {0, filmReviewBatch}} {
		x, first := digitalFilm(t, 2, nil)
		x.s.filmReviewFor = tc.lasts
		c := x.s.d.Catalog.(*catalog.Catalog)
		film := x.cat.titles[first]
		film.Released = x.now.AddDate(0, 0, -36)
		for i := range films {
			film.Key, film.IDs = core.MovieKey(int64(100+i)), core.IDs{TMDB: int64(100 + i)}
			if err := c.UpsertTitle(t.Context(), film, true); err != nil {
				t.Fatal(err)
			}
			x.exec(t, `INSERT INTO catalog_home_release(key,checked,theatrical,earliest_ts) VALUES(?,1,1,?)`, int64(film.Key), x.now.AddDate(0, 0, 2).Unix())
			r := core.Release{ID: film.Key.String(), Name: realHomeCopy, Indexer: "Fake", NZBURL: "https://secret.invalid/" + film.Key.String(), PubDate: x.now.AddDate(0, 0, -4)}
			if err := x.s.remember(t.Context(), x.f.sources[0], film, r, x.s.policy()); err != nil {
				t.Fatal(err)
			}
		}
		if err := x.s.reviewFilms(t.Context()); err != nil {
			t.Fatal(err)
		}
		var out int
		if err := x.s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM catalog_home_release_sources`).Scan(&out); err != nil || out != tc.want {
			t.Errorf("one cycle of %v found %d films out, %v, want %d", tc.lasts, out, err, tc.want)
		}
	}
}

// oldDates is a catalogue as 0.4.1 left it: of a film in cinemas with a home date ahead
// it has only the home date. asked counts the questions to TMDB.
type oldDates struct {
	*catalog.Catalog
	answers string // "yes", "error", "hangs" or "no key"
	asked   int
	ask     func(core.RatingKey)
}

func (c *oldDates) ReadReleaseDates(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	var late error
	switch c.answers {
	case "no key":
		return c.CachedTitle(ctx, key)
	case "hangs":
		late = context.DeadlineExceeded
	case "yes":
		c.ask(key)
	}
	c.asked++
	t, err := c.CachedTitle(ctx, key)
	if c.answers != "yes" {
		err = errors.Join(err, catalog.ErrReleaseDatesUnanswered, late)
	}
	return t, err
}

// oldFilm is such a film, released 40 days ago.
func oldFilm(t *testing.T, mode string, home int, answers, name string, posted int) (*fixture, *oldDates, core.RatingKey) {
	t.Helper()
	x, key := filmFixture(t)
	x.c.Availability.Mode, x.c.Availability.MovieMode = mode, mode
	if mode == config.ModeDigital {
		x.c.Catalog.ReleaseMode = mode
	}
	c, err := catalog.New(x.s.db, nil, x.c.Catalog, nil, catalog.WithNow(func() time.Time { return x.now }))
	if err != nil {
		t.Fatal(err)
	}
	film := x.cat.titles[key]
	film.Released = x.now.AddDate(0, 0, -40)
	if err := c.UpsertTitle(t.Context(), film, true); err != nil {
		t.Fatal(err)
	}
	day := x.now.AddDate(0, 0, home).Unix()
	x.exec(t, `INSERT INTO catalog_home_release(key,checked,theatrical,earliest_ts) VALUES(?,1,1,?)`, int64(key), day)
	x.exec(t, `INSERT INTO catalog_home_release_dates(key,country,kind,released_ts) VALUES(?,'US',4,?)`, int64(key), day)
	old := &oldDates{Catalog: c, answers: answers, ask: func(key core.RatingKey) {
		x.exec(t, `INSERT INTO catalog_home_release_dates(key,country,kind,released_ts) VALUES(?,'US',3,?) ON CONFLICT DO NOTHING`, int64(key), film.Released.Unix())
		if err := c.UpsertTitle(t.Context(), film, true); err != nil { // forgets the title as it was read
			t.Fatal(err)
		}
	}}
	x.s.d.Catalog = old
	r := core.Release{ID: name, Name: name, Indexer: "Fake", NZBURL: "https://secret.invalid/" + name, PubDate: film.Released.AddDate(0, 0, posted)}
	if err := x.s.remember(t.Context(), x.f.sources[0], film, r, x.s.policy()); err != nil {
		t.Fatal(err)
	}
	return x, old, key
}

func (x *fixture) update(t *testing.T, key core.RatingKey) {
	t.Helper()
	tx, err := x.s.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, step := range []store.BackfillChunk{homeReleaseSourcesChunk(store.DialectOf(x.s.db)), moviePublicationChunk(store.DialectOf(x.s.db))} {
		if _, _, err := step(t.Context(), tx, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// A film that 0.4.1 shows never vanishes in the update because of the dates that 0.4.1
// kept, whether TMDB answers, fails, hangs or has no key. It goes only after an answer,
// for a copy that was filmed in a cinema.
func TestUpdateKeepsShownFilmsWithOldDates(t *testing.T) {
	const beforeStart = "Harbor.Lights.2026.1080p.NF.WEB-DL.DDP5.1.H.264-GRPD" // posted before anybody had seen the film
	for _, home := range []int{3, 30} {
		for _, answers := range []string{"yes", "error", "hangs", "no key"} {
			for name, posted := range map[string]int{realHomeCopy: 32, serviceCopy: 5, screenNamedWeb: 5, beforeStart: -10} {
				x, old, key := oldFilm(t, config.ModePlayable, home, answers, name, posted)
				x.exec(t, `INSERT INTO availability_gate(policy,rating_key,source_id,first_playable_at,updated_at,closed) VALUES(?,?,'f',1,1,0)`, x.s.currentGatePolicy(), int64(key))
				if !x.digitalFilmShown(t, key) {
					t.Fatal("not shown before the update")
				}
				x.update(t, key)
				wrong := answers == "yes" && (name == screenNamedWeb || name == beforeStart) && home > 3
				for minute := range 5 {
					if !x.digitalFilmShown(t, key) && !(wrong && minute > 0) {
						t.Fatalf("home in %d days, TMDB %q, %s: gone after %d minutes", home, answers, name, minute)
					}
					if err := x.s.Cycle(t.Context()); err != nil {
						t.Fatal(err)
					}
					x.now = x.now.Add(time.Minute)
				}
				if wrong && x.digitalFilmShown(t, key) {
					t.Errorf("home in %d days: the filmed screen still shows the film", home)
				}
				if old.asked > 4 {
					t.Errorf("TMDB %q: asked %d times in five minutes about one film", answers, old.asked)
				}
			}
		}
	}
}

// A film that is hidden, because a beta took its opening away and refused its copies for
// these dates, comes back by itself once TMDB answers, in both ways to show films.
func TestHiddenFilmWithOldDatesComesBack(t *testing.T) {
	for i, mode := range []string{config.ModePlayable, config.ModeDigital, config.ModePlayable, config.ModeDigital} {
		reason := []string{releasepolicy.PostedBeforeScreening, releasepolicy.PostedBeforeHomeRelease}[i/2]
		for _, home := range []int{3, 30} {
			x, old, key := oldFilm(t, mode, home, "error", realHomeCopy, 32)
			x.exec(t, `UPDATE availability_releases SET state='policy',reason=?,next_check=?`, reason, x.now.AddDate(0, 0, 1).Unix())
			x.update(t, key)
			for _, answers := range []string{"error", "yes"} {
				old.answers = answers
				for range 5 {
					if err := x.s.Cycle(t.Context()); err != nil {
						t.Fatal(err)
					}
					x.now = x.now.Add(time.Minute)
				}
				if got := x.digitalFilmShown(t, key); got != (answers == "yes") {
					t.Errorf("%s, home in %d days, TMDB %q: shown=%v", mode, home, answers, got)
				}
				x.now = x.now.Add(catalog.ReleaseDatesRetry)
			}
		}
	}
}

// The mark of a film with a real copy isn't taken away for the dates that an earlier
// version left out.
func TestMarkIsKeptForOldDates(t *testing.T) {
	for _, answers := range []string{"yes", "error", "hangs", "no key"} {
		x, _, key := oldFilm(t, config.ModeDigital, 3, answers, realHomeCopy, 32)
		x.exec(t, `INSERT INTO catalog_home_release_sources(key) VALUES(?)`, int64(key))
		for range 5 {
			if err := x.s.Cycle(t.Context()); err != nil {
				t.Fatal(err)
			}
			if !x.digitalFilmShown(t, key) {
				t.Fatalf("TMDB %q: the mark is gone", answers)
			}
			x.now = x.now.Add(time.Minute)
		}
	}
}

// A saved copy is judged by its name as this version reads it, not by what the version
// that saved it made of the name. What only the source had stated stays.
func TestSavedCopiesAreReadAgain(t *testing.T) {
	x, key := filmFixture(t)
	film := x.cat.titles[key]
	for name, tc := range map[string]struct {
		release core.Release
		want    core.ReleaseInfo
	}{
		"read otherwise by an earlier version": {
			core.Release{Name: realHomeCopy, Info: core.ReleaseInfo{Title: "Harbor Lights AMZN", Year: 2026, Source: core.SourceCam}},
			core.ReleaseInfo{Title: "Harbor Lights", Year: 2026, Source: core.SourceWEBDL, Group: "GRPB"}},
		"a language that only the indexer states": {
			core.Release{Name: realHomeCopy, Info: core.ReleaseInfo{Title: "Harbor Lights", Year: 2026, Source: core.SourceWEBDL, Languages: []string{"German"}}},
			core.ReleaseInfo{Title: "Harbor Lights", Year: 2026, Source: core.SourceWEBDL, Group: "GRPB", Languages: []string{"German"}}},
		"a language in the name and one stated": {
			core.Release{Name: "Harbor.Lights.2026.French.1080p.WEB-DL.H.264-GRPB", IndexerAudioLanguages: []string{"German"}, Info: core.ReleaseInfo{Title: "Harbor Lights", Year: 2026, Languages: []string{"Italian"}}},
			core.ReleaseInfo{Title: "Harbor Lights", Year: 2026, Source: core.SourceWEBDL, Group: "GRPB", Languages: []string{"french", "german", "Italian"}}},
		"a language in the name and one from an add-on": {
			core.Release{Name: "Harbor.Lights.2026.French.1080p.WEB-DL.H.264-GRPB", Info: core.ReleaseInfo{Title: "Harbor Lights", Year: 2026, Languages: []string{"french", "German"}}},
			core.ReleaseInfo{Title: "Harbor Lights", Year: 2026, Source: core.SourceWEBDL, Group: "GRPB", Languages: []string{"french", "German"}}},
		"a plugin's copy with a plain name": {
			core.Release{Name: "video file 01", Info: core.ReleaseInfo{Title: "Harbor Lights", Year: 2026, Source: core.SourceWEBDL, Height: 1080}},
			core.ReleaseInfo{Title: "Harbor Lights", Year: 2026, Source: core.SourceWEBDL, Height: 1080}},
	} {
		tc.release.ID, tc.release.Indexer, tc.release.NZBURL, tc.release.PubDate = "a", "Fake", "https://secret.invalid/a", x.now.AddDate(0, 0, -2)
		x.exec(t, `DELETE FROM availability_releases`)
		if err := x.s.remember(t.Context(), x.f.sources[0], film, tc.release, x.s.policy()); err != nil {
			t.Fatal(err)
		}
		copies := x.s.FilmCopies(t.Context(), &film)
		if len(copies) != 1 {
			t.Fatalf("%s: %d copies", name, len(copies))
		}
		got := copies[0].Info
		if got.Title != tc.want.Title || got.Year != tc.want.Year || got.Source != tc.want.Source || got.Group != tc.want.Group || got.Height < tc.want.Height || !slices.Equal(got.Languages, tc.want.Languages) {
			t.Errorf("%s: read as %+v", name, got)
		}
		if !releasepolicy.NamesHomeSource(copies[0]) || !releasepolicy.FitsFilm(&film, copies[0]) {
			t.Errorf("%s: is no home copy of the film", name)
		}
	}
}

// languageValidator is an owner's profile that takes only one language.
type languageValidator struct{ *filmValidator }

func (v *languageValidator) FeedEvaluation(context.Context) (core.FeedEvaluation, error) {
	return languageEvaluation{}, nil
}

type languageEvaluation struct{ filmEvaluation }

func (languageEvaluation) Evaluate(_ context.Context, _ *core.Title, rs []core.Release) ([]core.FeedVerdict, error) {
	out := make([]core.FeedVerdict, len(rs))
	for i, r := range rs {
		if !slices.Contains(r.Info.Languages, "German") {
			out[i] = core.FeedVerdict{Reason: "audio language absent: German"}
		}
	}
	return out, nil
}

// An open film whose copy is German only by the word of its indexer or add-on stays open for an owner
// who wants German.
func TestOpenFilmKeepsTheLanguageItsIndexerStated(t *testing.T) {
	for name, stated := range map[string]bool{realHomeCopy: true, "Harbor.Lights.2026.1080p.WEB-DL.H.264-GRPB": false,
		"Harbor.Lights.2026.French.1080p.WEB-DL.H.264-GRPB": true} { // an add-on states it beside the name's own
		x, key := filmFixture(t)
		x.s.d.Validator = &languageValidator{&filmValidator{fakeValidator: x.v}}
		film := x.cat.titles[key]
		r := core.Release{ID: "a", Name: name, Indexer: "Fake", NZBURL: "https://secret.invalid/a", PubDate: x.now.AddDate(0, 0, -2),
			Info: core.ReleaseInfo{Title: "Harbor Lights", Year: 2026, Source: core.SourceWEBDL}}
		if stated {
			r.Info.Languages = []string{"German"}
		}
		if err := x.s.remember(t.Context(), x.f.sources[0], film, r, x.s.policy()); err != nil {
			t.Fatal(err)
		}
		x.exec(t, `INSERT INTO availability_gate(policy,rating_key,source_id,first_playable_at,updated_at,closed) VALUES('other settings',?,'f',1,1,0)`, int64(key))
		_, closed, err := x.s.evaluateCarriedGates(t.Context(), x.s.discoverySnapshot(), []core.RatingKey{key}, map[core.RatingKey]*core.Title{key: &film})
		if err != nil || (len(closed) == 0) != stated {
			t.Errorf("%s, stated German=%v: closed %v, %v", name, stated, closed, err)
		}
	}
}

// An opening from other settings is carried. Until the update has marked its film to be
// judged again it isn't closed either for dates that 0.4.1 left out, only for the settings.
func TestCarriedFilmWithOldDatesStays(t *testing.T) {
	for _, home := range []int{3, 30} {
		for _, answers := range []string{"error", "hangs", "no key"} {
			x, _, key := oldFilm(t, config.ModePlayable, home, answers, screenNamedWeb, 5)
			x.exec(t, `INSERT INTO availability_gate(policy,rating_key,source_id,first_playable_at,updated_at,closed) VALUES('other settings',?,'f',1,1,0)`, int64(key))
			if _, err := x.s.reviewCarriedGates(t.Context()); err != nil {
				t.Fatal(err)
			}
			if !x.digitalFilmShown(t, key) {
				t.Errorf("home in %d days, TMDB %q: closed before the update marked it", home, answers)
			}
		}
	}
}

// From day 60 on a film is in the lists without an opening, also with a copy from its
// first weeks (which plays then if it names its service, see the resolver's row).
func TestFilmPastItsWindowShowsWithoutAnOpening(t *testing.T) {
	for days, want := range map[int]bool{59: false, 61: true} {
		x, key := filmFixture(t)
		film := x.cat.titles[key]
		film.Released, film.CinemaReleased = x.now.AddDate(0, 0, -days), x.now.AddDate(0, 0, -days)
		film.HomeVideoReleased, film.HomeReleased = time.Time{}, time.Time{}
		x.cat.titles[key] = film
		r := core.Release{ID: "a", Name: serviceCopy, Indexer: "Fake", NZBURL: "https://secret.invalid/a", PubDate: film.Released.AddDate(0, 0, 5)}
		if err := x.s.remember(t.Context(), x.f.sources[0], film, r, x.s.policy()); err != nil {
			t.Fatal(err)
		}
		if got := x.filmShown(t, key); got != want {
			t.Errorf("day %d: shown=%v, want %v", days, got, want)
		}
	}
}

// Somebody presses Play on a film that an older version shows for filmed screens only,
// before, while or after the update judges it. The search brings the same copies from an
// add-on, which says no posting time, and copies of other films, one from a streaming
// service. The film goes all the same, and one with a real copy stays.
func TestPlayDoesNotKeepAFalselyShownFilm(t *testing.T) {
	const addon = "Harbor.Lights.2026.720p.WEB.H.264-GRPE"
	for i, real := range []bool{false, true, false, true} {
		mode := []string{config.ModePlayable, config.ModeDigital}[i/2]
		for _, when := range []string{"never", "before", "between", "after", "every day"} {
			x, _, key := oldFilm(t, mode, 30, "yes", screenNamedWeb, 5)
			film := x.cat.titles[key]
			film.Released = x.now.AddDate(0, 0, -10) // ten days in cinemas
			film.CinemaReleased, film.FirstPublicScreening = film.Released, film.Released
			old := x.s.d.Catalog.(*oldDates)
			old.ask = func(core.RatingKey) {}
			if err := old.UpsertTitle(t.Context(), film, true); err != nil {
				t.Fatal(err)
			}
			x.exec(t, `INSERT INTO catalog_home_release_dates(key,country,kind,released_ts) VALUES(?,'US',3,?)`, int64(key), film.Released.Unix())
			x.exec(t, `DELETE FROM availability_releases`)
			x.s.d.Validator = &markValidator{filmValidator{fakeValidator: x.v}}
			saved := []core.Release{{ID: "a", Name: screenNamedWeb, PubDate: film.Released.AddDate(0, 0, 2)}}
			if real {
				saved = append(saved, core.Release{ID: "r", Name: serviceCopy, PubDate: film.Released.AddDate(0, 0, 5)})
			}
			for _, r := range saved {
				r.Indexer, r.NZBURL = "Fake", "https://secret.invalid/"+r.ID
				if err := x.s.remember(t.Context(), x.f.sources[0], film, r, x.s.policy()); err != nil {
					t.Fatal(err)
				}
			}
			if mode == config.ModePlayable {
				x.exec(t, `INSERT INTO availability_gate(policy,rating_key,source_id,first_playable_at,updated_at,closed) VALUES(?,?,'f',?,1,0)`, x.s.currentGatePolicy(), int64(key), x.now.Unix())
			} else {
				x.exec(t, `INSERT INTO catalog_home_release_sources(key) VALUES(?)`, int64(key))
			}
			x.now = x.now.Add(time.Minute)
			x.s.began = x.now.Unix() // the update; the first Play comes before its first cycle
			play := func() {
				t.Helper()
				found := slices.Clone(saved)
				found = append(found, core.Release{ID: "b", Name: screenNamedWeb}, core.Release{ID: "c", Name: addon},
					core.Release{ID: "d", Name: "Lights.Harbor.2026.1080p.AMZN.WEB-DL.DDP2.0.H.264-GRPF", PubDate: film.Released.AddDate(0, 0, 8)},
					core.Release{ID: "e", Name: "Harbor.Lights.A.Special.Look.2026.1080p.DSNP.WEB-DL.DDP5.1.H.264-GRPG", PubDate: film.Released.AddDate(0, 0, 3)},
					core.Release{ID: "f", Name: "Lights.Harbor.2026.1080p.WEB.H.264-GRPH", PubDate: film.Released.AddDate(0, 0, 15)})
				for i := range found {
					found[i].Indexer, found[i].NZBURL = "Fake", "https://secret.invalid/"+found[i].ID
				}
				if err := x.s.RecordSearch(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback), &film, found); err != nil {
					t.Fatal(err)
				}
			}
			cycle := func() {
				t.Helper()
				if err := x.s.Cycle(t.Context()); err != nil {
					t.Fatal(err)
				}
				x.now = x.now.Add(time.Minute)
			}
			if when == "before" {
				play()
			}
			x.update(t, key)
			if when == "between" {
				play()
			}
			cycle()
			cycle()
			if when == "after" {
				play()
			}
			for day := range 12 {
				if when == "every day" {
					play()
				}
				cycle()
				if got := x.digitalFilmShown(t, key); got != real {
					t.Errorf("%s, real copy=%v, Play %s, day %d: shown=%v", mode, real, when, day, got)
					break
				}
				x.now = x.now.AddDate(0, 0, 1)
			}
		}
	}
}

// What was there when a film was opened can be why people see it, what a search brings
// later can't: that holds the film only if it is real. The same goes for the mark of a
// film that shows because it is out at home.
func TestOnlyWhatWasThereCanHoldAShownFilm(t *testing.T) {
	const (
		turned  = "Lights.Harbor.2026.1080p.AMZN.WEB-DL.DDP2.0.H.264-GRPF"
		special = "Harbor.Lights.A.Special.Look.2026.1080p.DSNP.WEB-DL.DDP5.1.H.264-GRPG"
		whole   = int64(2 << 30)
		first   = "Harbor.Lights.2026.1080p.WEB.H.264-GRPJ"         // day 9
		second  = "Harbor.Lights.2026.1080p.AMZN.WEB-DL.H.264-GRPK" // day 12
	)
	filmed := core.Release{Name: screenNamedWeb}
	for name, tc := range map[string]struct {
		// before the opening, then until the update and after it; posted on day 2 and 5,
		// a real one on day 16 of 20
		before, between, after []core.Release
		stays                  bool
	}{
		"only filmed screens":                                     {before: []core.Release{filmed}},
		"other films, there before":                               {before: []core.Release{filmed, {Name: turned}, {Name: special}}},
		"other films, found later":                                {before: []core.Release{filmed}, after: []core.Release{{Name: turned}, {Name: special}}},
		"a fake with the exact name, before":                      {before: []core.Release{filmed, {Name: serviceCopy, Size: whole}}, stays: true},
		"a fake with the exact name, later":                       {before: []core.Release{filmed}, after: []core.Release{{Name: serviceCopy, Size: whole}}},
		"its only copy, of unknown size":                          {before: []core.Release{{Name: serviceCopy}}, after: []core.Release{{Name: serviceCopy}, {Name: turned}}, stays: true},
		"its only copy, small or large":                           {before: []core.Release{{Name: serviceCopy, Size: 350 << 20}}, after: []core.Release{{Name: turned}}, stays: true},
		"a copy from a service, found by the old version":         {before: []core.Release{filmed}, between: []core.Release{{Name: serviceCopy}}, stays: true},
		"opened on day 9, a service's on day 12, then the update": {before: []core.Release{{Name: first}}, between: []core.Release{{Name: second}}, after: []core.Release{{Name: turned}}, stays: true},
		"opened on day 9, the update, a service's on day 12":      {before: []core.Release{{Name: first}}, after: []core.Release{{Name: second}}},
		"another film's, found by the old version":                {before: []core.Release{filmed}, between: []core.Release{{Name: turned}, {Name: special}}},
		"a real copy, found later":                                {before: []core.Release{filmed}, after: []core.Release{{Name: realHomeCopy}}, stays: true},
		"nothing left from before, all doubted":                   {after: []core.Release{{Name: serviceCopy}}, stays: true},
	} {
		for _, mode := range []string{config.ModePlayable, config.ModeDigital} {
			t.Run(name+", "+mode, func(t *testing.T) {
				x, _, key := oldFilm(t, mode, 30, "yes", screenNamedWeb, 5)
				film := x.cat.titles[key]
				film.Released, film.Runtime = x.now.AddDate(0, 0, -20), 100*time.Minute
				old := x.s.d.Catalog.(*oldDates)
				old.ask = func(core.RatingKey) {}
				if err := old.UpsertTitle(t.Context(), film, true); err != nil {
					t.Fatal(err)
				}
				x.s.d.Validator = &markValidator{filmValidator{fakeValidator: x.v}}
				x.exec(t, `INSERT INTO catalog_home_release_dates(key,country,kind,released_ts) VALUES(?,'US',3,?)`, int64(key), film.Released.Unix())
				x.exec(t, `DELETE FROM availability_releases`)
				save := func(copies []core.Release, id string) {
					t.Helper()
					for i, r := range copies {
						r.ID, r.Indexer, r.NZBURL = fmt.Sprint(id, i), "Fake", fmt.Sprint("https://secret.invalid/", id, i)
						posted := map[string]int{screenNamedWeb: 2, realHomeCopy: 16, first: 9, second: 12}[r.Name]
						if posted == 0 {
							posted = 5
						}
						r.PubDate = film.Released.AddDate(0, 0, posted)
						if err := x.s.remember(t.Context(), x.f.sources[0], film, r, x.s.policy()); err != nil {
							t.Fatal(err)
						}
					}
				}
				save(tc.before, "before") // in the same second as the opening
				if mode == config.ModePlayable {
					x.exec(t, `INSERT INTO availability_gate(policy,rating_key,source_id,first_playable_at,updated_at,closed) VALUES('again:old',?,'f',?,1,0)`, int64(key), x.now.Unix())
				} else {
					x.exec(t, `INSERT INTO catalog_home_release_sources(key) VALUES(?)`, int64(key))
				}
				x.now = x.now.Add(time.Minute)
				save(tc.between, "between")
				x.now = x.now.Add(time.Minute)
				x.s.began = x.now.Unix() // the update; somebody plays the film before its first cycle
				x.now = x.now.Add(time.Minute)
				save(tc.after, "after")
				for range 4 {
					if err := x.s.Cycle(t.Context()); err != nil {
						t.Fatal(err)
					}
					x.now = x.now.Add(time.Minute)
				}
				if got := x.digitalFilmShown(t, key); got != tc.stays {
					t.Fatalf("shown=%v, want %v", got, tc.stays)
				}
			})
		}
	}
}

// markValidator says as the resolver does whether a copy shows that a film is out.
type markValidator struct{ filmValidator }

func (v *markValidator) HomeCopyReal(ctx context.Context, t *core.Title, rs []core.Release) bool {
	verdicts, err := filmEvaluation{}.Evaluate(ctx, t, rs)
	return err == nil && slices.ContainsFunc(verdicts, func(v core.FeedVerdict) bool { return v.Reason == "" })
}

// The beginning is the first start with these rules, stored before anybody can search.
// Later starts keep it.
func TestTheBeginningIsStoredOnce(t *testing.T) {
	x := setup(t)
	first := x.now
	if x.s.began != first.Unix() {
		t.Fatalf("began %d, want %d", x.s.began, first.Unix())
	}
	x.now = x.now.AddDate(0, 0, 3)
	again, err := New(x.s.d)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if again.began != first.Unix() {
		t.Fatalf("a later start moves the beginning to %d", again.began)
	}
	if store.DialectOf(x.s.db) != store.SQLite {
		return
	}
	// A later start only reads.
	x.exec(t, `CREATE TRIGGER refuse BEFORE INSERT ON catalog_meta BEGIN SELECT RAISE(ABORT,'written'); END`)
	reader := &Service{db: x.s.db, now: x.s.now}
	if reader.noteBeginning(t.Context()); reader.began != first.Unix() {
		t.Fatalf("a later start writes; the beginning is %d", reader.began)
	}
}
