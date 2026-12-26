package availability

import (
	"context"
	"testing"
	"time"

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
		open, marked     bool // marked: a new home copy may be noted
	}{
		{name: "never read", released: recent, open: true},
		{name: "in cinemas", released: recent, read: true, theatrical: true},
		{name: "only on TV", released: recent, read: true, open: true, marked: true},
		{name: "out in two days", released: recent, read: true, theatrical: true, home: now + 2*day, open: true, marked: true},
		{name: "out later", released: recent, read: true, theatrical: true, home: now + 9*day},
		{name: "out later, long after cinemas", released: now - 200*day, read: true, theatrical: true, home: now + 9*day},
		{name: "old, no home date", released: old, read: true, theatrical: true, open: true, marked: true},
		{name: "old, only back in cinemas", released: recent, year: 1985, read: true, theatrical: true, open: true, marked: true},
		{name: "old, new edition ahead", released: old, read: true, theatrical: true, home: now + 90*day, open: true, marked: true},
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
				kept, err := withoutPendingMovies(ctx, tx, d, []int64{key})
				if err != nil {
					t.Fatal(err)
				}
				if !visible || marks != 1 {
					t.Errorf("%s: hidden before it was judged: visible=%v, home copy mark kept=%v", film.name, visible, marks == 1)
				}
				if (again == 1) == film.open || again == 1 && due != 1 {
					t.Errorf("%s: judged again=%v, its copy due=%v, want %v", film.name, again == 1, due == 1, !film.open)
				}
				if (len(kept) == 1) != film.marked {
					t.Errorf("%s: may be marked=%v, want %v", film.name, len(kept) == 1, film.marked)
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

// filmFixture is a film in cinemas for six weeks with saved Usenet copies that are
// judged by the film rule.
func filmFixture(t *testing.T, names ...string) (*fixture, core.RatingKey) {
	t.Helper()
	x := setup(t)
	x.now = time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC)
	x.c.Availability.Verify = false
	x.c.Availability.CatchUp = false
	key := core.MovieKey(1)
	film := core.Title{Key: key, Type: core.TypeMovie, Title: "Harbor Lights", Year: 2026, Released: x.now.AddDate(0, 0, -44), CinemaReleased: x.now.AddDate(0, 0, -44),
		HomeVideoReleased: x.now.AddDate(0, 0, 4), HomeReleased: x.now.AddDate(0, 0, 4), HomeReleaseChecked: true, TheatricalReleaseKnown: true}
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
	for i, j := range releasepolicy.DefaultFilmRule.Judge(t, copies, time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC)).Copies {
		switch {
		case j.Use == releasepolicy.CopyDoubted:
			out[i] = core.FeedVerdict{Reason: releasepolicy.PostedBeforeHomeRelease, Volatile: true}
		case !j.Use.Shows():
			out[i] = core.FeedVerdict{Reason: j.Reason}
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
		{"every copy is missing", copies, core.ErrCopyGone, 20, realFilmChecks, false},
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

// A film whose only copies belong to another of its name closes after the update.
func TestFilmWithOnlyANamesakesCopiesClosesAfterTheUpdate(t *testing.T) {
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
	if x.s.visibleGateKeys(t.Context(), x.s.currentGatePolicy(), []core.RatingKey{key})[key] {
		t.Fatal("still shown for another film's copy")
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
