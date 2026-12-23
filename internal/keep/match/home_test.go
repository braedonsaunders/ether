package match

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

const day = 24 * time.Hour

// filmIn is a film that is known to have been in cinemas if it has a cinema date.
func filmIn(cinema, home time.Time) core.Title {
	return core.Title{TheatricalReleaseKnown: !cinema.IsZero(), Key: core.MovieKey(7), Type: core.TypeMovie, Title: "Paper Harbour", Released: cinema, HomeReleaseChecked: true, HomeReleased: home}
}

// onDisc is filmIn whose home date is a digital or disc one, not one on television.
func onDisc(cinema, home time.Time) core.Title {
	t := filmIn(cinema, home)
	t.HomeVideoReleased = home
	return t
}

func TestSearchFrom(t *testing.T) {
	now := executionTime
	at := func(days int) time.Time { return now.Add(time.Duration(days) * day) }
	never := time.Time{}
	manual, local, unchecked, show := filmIn(at(-10), at(30)), filmIn(at(-10), at(30)), filmIn(at(-10), at(-1)), episode
	manual.ManualType, local.Key, unchecked.HomeReleaseChecked = "movie", core.LocalKey(1), false
	show.Released = at(-1)
	soon := show
	soon.Released = at(1)
	for _, tc := range []struct {
		name       string
		title      core.Title
		rules      HomeRules
		search     bool
		from, date time.Time
	}{
		{"home date passed", filmIn(at(-60), at(-1)), HomeRules{}, true, never, never},
		{"home date today", filmIn(at(-60), now), HomeRules{}, true, never, never},
		{"home date tomorrow", filmIn(at(-60), at(1)), HomeRules{}, false, at(1), at(1)},
		{"14 days before it", filmIn(at(-60), at(14)), HomeRules{}, false, at(14), at(14)},
		{"15 days before it", filmIn(at(-60), at(15)), HomeRules{}, false, at(15), at(15)},
		{"home date after the window", filmIn(at(-150), at(21)), HomeRules{}, false, at(21), at(21)},
		{"later by the owner's offset", filmIn(at(-60), at(-1)), HomeRules{OffsetDays: 7}, false, at(6), at(-1)},
		{"earlier by it", filmIn(at(-60), at(5)), HomeRules{OffsetDays: -7}, true, never, never},
		{"no home date", filmIn(at(-10), never), HomeRules{}, false, at(110), never},
		{"no home date, never asked for", unchecked, HomeRules{}, false, at(110), never},
		{"no home date, the window over", filmIn(at(-150), never), HomeRules{}, true, never, never},
		{"1985, a new edition next March", filmIn(time.Date(1985, 6, 1, 0, 0, 0, 0, time.UTC), at(90)), HomeRules{}, true, never, never},
		{"13 months ago, a home date ahead", filmIn(now.AddDate(0, -13, 0), at(30)), HomeRules{}, true, never, never},
		{"40 years ago, no home date", filmIn(now.AddDate(-40, 0, 0), never), HomeRules{}, true, never, never},
		{"no date at all", filmIn(never, never), HomeRules{Mode: config.ModeImmediate}, false, never, never},
		{"no date at all, seen", filmIn(never, never), HomeRules{Seen: true}, true, never, never},
		{"only a home date, ahead", filmIn(never, at(10)), HomeRules{}, false, at(10), at(10)},
		{"only a home date, passed", filmIn(never, at(-10)), HomeRules{}, true, never, never},
		{"not in cinemas yet", filmIn(at(3), at(90)), HomeRules{Mode: config.ModeImmediate, Seen: true, Pinned: true}, false, at(3), never},
		{"mode immediate", filmIn(at(-10), at(30)), HomeRules{Mode: config.ModeImmediate}, true, at(30), at(30)},
		{"mode playable", filmIn(at(-10), at(30)), HomeRules{Mode: config.ModePlayable}, false, at(30), at(30)},
		{"seen, no home date", filmIn(at(-45), never), HomeRules{Seen: true}, true, at(75), never},
		{"seen, no home date, its first weeks in cinemas", filmIn(at(-20), never), HomeRules{Seen: true}, false, at(100), never},
		{"seen long before the home date", onDisc(at(-45), at(30)), HomeRules{Seen: true}, false, at(30), at(30)},
		{"seen shortly before it", onDisc(at(-45), at(10)), HomeRules{Seen: true}, false, at(10), at(10)},
		{"seen the day before it", onDisc(at(-45), at(1)), HomeRules{Seen: true}, true, at(1), at(1)},
		{"seen after it, later by the owner's offset", onDisc(at(-45), at(-1)), HomeRules{Seen: true, OffsetDays: 7}, true, at(6), at(-1)},
		{"seen, only a date on television", filmIn(at(-45), at(30)), HomeRules{Seen: true}, true, at(30), at(30)},
		{"pinned", filmIn(at(-10), never), HomeRules{Pinned: true}, true, at(110), never},
		{"the owner's own title", manual, HomeRules{}, true, never, never},
		{"a local film", local, HomeRules{}, true, never, never},
		{"an episode", show, HomeRules{}, true, never, never},
		{"an episode tomorrow", soon, HomeRules{}, false, at(1), never},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := SearchFrom(&tc.title, tc.rules, now)
			if f.Search != tc.search || !f.From.Equal(tc.from) || !f.Date.Equal(tc.date) {
				t.Errorf("got %+v", f)
			}
		})
	}
}

// Where a digital or disc date is known, that is the home date, however early the
// film is on television. A date on television counts where there is no other.
func TestHomeDate(t *testing.T) {
	now := executionTime
	at := func(days int) time.Time { return now.Add(time.Duration(days) * day) }
	never := time.Time{}
	for _, tc := range []struct {
		name       string
		tv, disc   time.Time
		offset     int
		home       bool // no recording is too early any more
		search     bool
		from, date time.Time
	}{
		{"only television, passed", at(-5), never, 0, true, true, never, never},
		{"only television, ahead", at(5), never, 0, false, false, at(5), at(5)},
		{"only television, later by the offset", at(-5), never, 7, true, false, at(2), at(-5)},
		{"television before digital", at(-5), at(30), 0, false, false, at(30), at(30)},
		{"television before digital, later by the offset", at(-5), at(30), 7, false, false, at(37), at(30)},
		{"television before digital, earlier by the offset", at(-5), at(5), -7, false, true, never, never},
		{"digital before television", at(5), at(-5), 0, true, true, never, never},
		{"digital before television, later by the offset", at(5), at(-5), 7, true, false, at(2), at(-5)},
		{"neither", never, never, 0, false, false, at(75), never},
		{"neither, with an offset", never, never, 7, false, false, at(75), never},
	} {
		film := filmIn(at(-45), tc.tv)
		if film.HomeVideoReleased = tc.disc; tc.tv.IsZero() || !tc.disc.IsZero() && tc.disc.Before(tc.tv) {
			film.HomeReleased = tc.disc // the earliest of all
		}
		f := SearchFrom(&film, HomeRules{OffsetDays: tc.offset}, now)
		if f.Home != tc.home || f.Search != tc.search || !f.From.Equal(tc.from) || !f.Date.Equal(tc.date) {
			t.Errorf("%s: %+v", tc.name, f)
		}
	}
}

// Before the home release a cinema recording or a screener is told by its name or
// by what its source says; after it none is too early.
func TestTooEarly(t *testing.T) {
	for _, r := range []struct {
		name   string
		source core.Source
		early  bool
	}{
		{"Paper.Harbour.2030.1080p.HDCAM.x264-GRP", "", true},
		{"Paper.Harbour.2030.1080p.TELESYNC.x264-GRP", "", true},
		{"Paper.Harbour.2030.WORKPRINT.x264-GRP", "", true},
		{"Paper.Harbour.2030.DVDSCR.x264-GRP", "", true},
		{"Paper.Harbour.2030.1080p.WEB-DL", core.SourceCam, true},
		{"Paper.Harbour.2030.1080p.WEB-DL.H264-GRP", "", false},
		{"Paper.Harbour.2030.1080p.x264-GRP", "", false},
	} {
		rel := core.Release{Name: r.name, Info: core.ReleaseInfo{Source: r.source}}
		if (Film{Out: true}).tooEarly(rel) != r.early || (Film{Out: true, Home: true}).tooEarly(rel) {
			t.Errorf("%s, %q", r.name, r.source)
		}
	}
}

// cinemaFilm is a kept film in cinemas that is out at home in 30 days, and its
// job of this kind; searches counts the searches.
func cinemaFilm(t *testing.T, kind keep.JobKind) (s Sources, j keep.Job, searches *int) {
	ctx := t.Context()
	s, _ = execution(t)
	film := filmIn(executionTime.Add(-10*day), executionTime.Add(30*day))
	k := must(s.Store.Add(ctx, keep.Keep{TitleKey: film.Key, Profile: "HD"}, keep.Reason{Reason: "owner", Source: "1"}))
	j = leaseJob(t, s, must(s.Store.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: kind})))
	searches = new(int)
	s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return &film, nil }
	s.Home = func(context.Context, *core.Title) (HomeRules, error) { return HomeRules{}, nil }
	s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
		*searches++
		return filmRows(), nil
	}
	return s, j, searches
}

func filmRows() []core.Release {
	rows := rankedRows(2)
	for i, name := range []string{"Paper.Harbour.2030.1080p.HDCAM.x264-GRP", "Paper.Harbour.2030.1080p.WEB-DL.H264-GRP"} {
		rows[i].Name, rows[i].Target = name, nil
	}
	return rows
}

func TestFilmWaitsForItsHomeRelease(t *testing.T) {
	ctx := t.Context()
	waits := func(t *testing.T, r runner.Result) {
		t.Helper()
		if r.Verdict != runner.Unreleased || !r.ReleaseDate.Equal(executionTime.Add(30*day)) || r.Err != nil || r.Search != nil || len(r.Attempts) != 0 || r.ResumeRelease != "" {
			t.Fatalf("got %+v", r)
		}
	}
	t.Run("kept", func(t *testing.T) {
		s, j, searches := cinemaFilm(t, keep.JobAdd)
		waits(t, s.NewPass().Run(ctx, j))
		s.Stored = func(context.Context, *core.Title, string) ([]core.Release, error) { return filmRows()[1:], nil }
		waits(t, s.NewPass().Run(ctx, j)) // known, and on no account
		if *searches != 0 {
			t.Fatal("searched")
		}
	})
	t.Run("on an account", func(t *testing.T) {
		for state, want := range map[debrid.ObservedState]runner.Verdict{debrid.ObservedFinished: runner.Matched, debrid.ObservedTransfer: runner.Downloading} {
			s, j, searches := cinemaFilm(t, keep.JobAdd)
			s.Stored = func(context.Context, *core.Title, string) ([]core.Release, error) { return filmRows()[1:], nil }
			a := s.Inventories(ctx)[0]
			a.Items = map[string][]debrid.KeepItem{rankedHash(1): {{ID: "item", State: state}}}
			a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
				return []debrid.KeepFile{file("Paper.Harbour.mkv")}, nil
			}
			s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
			r := s.NewPass().Run(ctx, j)
			if r.Release != nil {
				defer r.Release()
			}
			if r.Verdict != want || (r.Publish != nil || r.Settle != nil) != (want == runner.Matched) || r.Search != nil || *searches != 0 {
				t.Errorf("%v: %+v, %d searches", state, r, *searches)
			}
		}
	})
	t.Run("rules unknown", func(t *testing.T) {
		s, j, searches := cinemaFilm(t, keep.JobAdd)
		s.Home = func(context.Context, *core.Title) (HomeRules, error) { return HomeRules{}, core.ErrSourceUnavailable }
		if r := s.NewPass().Run(ctx, j); r.Verdict != runner.Retry || r.Err == nil || *searches != 0 {
			t.Fatal(r)
		}
		j.Kind = keep.JobRetry // a person does not wait for them
		if r := s.NewPass().Run(ctx, j); r.Verdict != runner.AwaitingAdd || *searches != 1 {
			t.Fatal(r, *searches)
		}
	})
}

// Before the home release Keep adds no cinema recording by itself, also where
// the profile and the mode let it search; a person's Search adds what ranks best.
func TestNoCinemaRecordingByItself(t *testing.T) {
	for kind, want := range map[keep.JobKind]string{keep.JobAdd: "r001", keep.JobRetry: "r000"} {
		s, j, searches := cinemaFilm(t, kind)
		s.Home = func(context.Context, *core.Title) (HomeRules, error) {
			return HomeRules{Mode: config.ModeImmediate}, nil
		}
		added := ""
		s.Add = func(_ context.Context, _ string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
			added = q.Release.ID
			return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, core.ErrWaitingForSlot
		}
		s.NewPass().Run(t.Context(), j)
		if added != want || *searches != 1 {
			t.Errorf("%s: added %q, want %q, %d searches", kind, added, want, *searches)
		}
	}
}

// A cinema recording that an account has is bound only for a person who asked.
func TestHeldCinemaRecording(t *testing.T) {
	for kind, want := range map[keep.JobKind]runner.Verdict{keep.JobAdd: runner.Unreleased, keep.JobRetry: runner.Matched} {
		s, j, _ := cinemaFilm(t, kind)
		s.Stored = func(context.Context, *core.Title, string) ([]core.Release, error) { return filmRows()[:1], nil }
		a := s.Inventories(t.Context())[0]
		a.Items = map[string][]debrid.KeepItem{rankedHash(0): {{ID: "item", State: debrid.ObservedFinished}}}
		a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
			return []debrid.KeepFile{file("Paper.Harbour.mkv")}, nil
		}
		s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
		r := s.NewPass().Run(t.Context(), j)
		if r.Release != nil {
			r.Release()
		}
		if r.Verdict != want {
			t.Errorf("%s: %+v", kind, r)
		}
	}
}

// filmRun is a cinemaFilm whose job the real runner takes and writes, with a
// clock of its own. Every look is a runner of its own, as after a restart.
type filmRun struct {
	Sources
	*testing.T
	now      time.Time
	key      core.RatingKey
	searches *int
	sent     []string
	answer   func(debrid.KeepAdd) (debrid.KeepReceipt, error)
}

func newFilmRun(t *testing.T) *filmRun {
	s, j, searches := cinemaFilm(t, keep.JobAdd)
	w := &filmRun{Sources: s, T: t, now: executionTime, key: j.TitleKey, searches: searches}
	w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return w.now, nil })
	j.Status, j.LeaseUntil = keep.JobQueued, time.Time{}
	must(w.Store.UpdateJob(t.Context(), j))
	must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET status='cancelled',due_at=NULL WHERE title_key=?`, int64(episode.Key)))
	w.Offered = func(_ context.Context, _ *core.Title, _ string, r core.Release) ([]core.Release, error) {
		return []core.Release{r}, nil
	}
	w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		r, err := w.answer(q)
		if r.Outcome != debrid.KeepUnsent {
			check(t, authorize(ctx, id, q))
		}
		w.sent = append(w.sent, q.Release.ID)
		return r, err
	}
	return w
}

func (w *filmRun) job() keep.Job {
	w.Helper()
	k := must(w.Store.Find(w.Context(), w.key, keep.ScopeTitle, keep.AutoSlot))
	jobs := must(w.Store.Jobs(w.Context(), k.ID))
	return jobs[len(jobs)-1]
}

func (w *filmRun) search() {
	w.Helper()
	must(keep.Service{Store: w.Store}.Act(w.Context(), keep.Principal{ID: 1, Owner: true}, w.key, keep.ActionSearch))
}

// look lets the time pass and the runner take the job until it waits.
func (w *filmRun) look(after time.Duration) keep.Job {
	w.Helper()
	w.now = w.now.Add(after)
	before := w.job()
	ctx, stop := context.WithTimeout(w.Context(), time.Minute)
	done := make(chan struct{})
	go func() {
		defer close(done)
		c := cluster.NewSolo(cluster.Local{Roles: config.NodeRoles{config.RoleServer}, Identity: cluster.Identity{NodeID: "node"}}, nil)
		runner.Runner{Store: w.Store, Enabled: func() bool { return true }, Cluster: c, NewPass: w.LeaderPass}.Run(ctx)
	}()
	defer func() { stop(); <-done }()
	for ; ctx.Err() == nil; time.Sleep(5 * time.Millisecond) {
		if j := w.job(); j.Revision > before.Revision && (j.Status == keep.JobParked && j.WaitUntil.After(w.now) || j.Status == keep.JobDone || j.Status == keep.JobFailed) {
			return j
		}
	}
	w.Fatalf("the job did not come to wait: %+v", w.job())
	return keep.Job{}
}

// A person's Search is one search. A full account, a restart and a refusal go on
// with what it found; then the film waits, until it is out at home.
func TestSearchOfFilmIsOneSearch(t *testing.T) {
	w := newFilmRun(t)
	if j := w.look(0); j.Outcome != keep.JobUnreleased || *w.searches != 0 {
		t.Fatalf("kept: %+v", j)
	}
	w.search()
	w.answer = func(debrid.KeepAdd) (debrid.KeepReceipt, error) {
		return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, core.ErrDownloadLimit
	}
	full := func(j keep.Job, adds int) {
		t.Helper()
		found, ok := j.Answer()
		if j.Status != keep.JobParked || j.Adds != adds || *w.searches != 1 || !ok || len(found) != 2 || found[0].Release != "r000" || found[1].Release != "r001" {
			t.Fatalf("%+v, %d searches, sent %v", j, *w.searches, w.sent)
		}
	}
	full(w.look(time.Minute), 0)
	full(w.look(7*time.Hour), 0)
	w.sent = nil
	w.answer = func(debrid.KeepAdd) (debrid.KeepReceipt, error) {
		return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, debrid.ErrBlockedHash
	}
	j := w.look(7 * time.Hour)
	if _, ok := j.Answer(); !ok || j.Outcome != keep.JobUnreleased || !slices.Equal(w.sent, []string{"r000", "r001"}) || *w.searches != 1 {
		t.Fatalf("refused: %+v, sent %v, %d searches", j, w.sent, *w.searches)
	}
	if j = w.look(8 * day); j.Outcome != keep.JobUnreleased || *w.searches != 1 {
		t.Fatalf("a week later: %+v, %d searches", j, *w.searches)
	}
	if w.look(30 * day); *w.searches != 2 {
		t.Fatalf("out at home: %d searches", *w.searches)
	}
}

// A search that no source answered leaves the person's request as it is.
func TestUnansweredSearchOfFilm(t *testing.T) {
	w := newFilmRun(t)
	w.look(0)
	w.search()
	w.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
		*w.searches++
		return nil, core.ErrSourceUnavailable
	}
	for i, after := range []time.Duration{time.Minute, day} {
		j := w.look(after)
		if _, ok := j.Answer(); ok || j.Outcome != keep.JobWaiting || *w.searches != i+1 {
			t.Fatalf("%+v, %d searches", j, *w.searches)
		}
	}
	w.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { *w.searches++; return nil, nil }
	if j := w.look(day); j.Outcome != keep.JobNoRelease {
		t.Fatalf("nothing found: %+v", j)
	}
	if j := w.look(7 * time.Hour); j.Outcome != keep.JobUnreleased || *w.searches != 3 {
		t.Fatalf("after it: %+v, %d searches", j, *w.searches)
	}
}

// An add begun while films were searched at once is followed without a search
// when they are not any more.
func TestOpenAddOfFilmGoesOn(t *testing.T) {
	w := newFilmRun(t)
	mode := config.ModeImmediate
	w.Home = func(context.Context, *core.Title) (HomeRules, error) { return HomeRules{Mode: mode}, nil }
	w.answer = func(debrid.KeepAdd) (debrid.KeepReceipt, error) {
		return debrid.KeepReceipt{Outcome: debrid.KeepPending, Sent: true, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
	}
	if j := w.look(0); j.Outcome != keep.JobDownloading || !slices.Equal(w.sent, []string{"r001"}) || *w.searches != 1 {
		t.Fatalf("%+v, sent %v", j, w.sent)
	}
	mode = config.ModeDigital
	a := w.Inventories(t.Context())[0]
	a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
		return nil, debrid.ErrFilesIncomplete
	}
	w.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
	r := w.NewPass().Run(t.Context(), leaseJob(t, w.Sources, w.job()))
	if r.Verdict != runner.Downloading || r.Err != nil || *w.searches != 1 || len(w.sent) != 1 {
		t.Fatalf("%+v, %d searches", r, *w.searches)
	}
}

// A film without any date is looked at every week, and searched for nobody.
func TestFilmWithoutDates(t *testing.T) {
	w := newFilmRun(t)
	film := filmIn(time.Time{}, time.Time{})
	w.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return &film, nil }
	for _, after := range []time.Duration{0, 8 * day} {
		if j := w.look(after); j.Outcome != keep.JobUnreleased || j.Park != "" || !j.WaitUntil.Equal(w.now.Add(7*day)) || *w.searches != 0 {
			t.Fatalf("%+v", j)
		}
	}
}

// offers has the job try these rows of the feeds now, as the leader does.
func (w *filmRun) offers(rows ...core.Release) {
	w.Helper()
	j := w.job()
	must(dbOf(w.Store).ExecContext(w.Context(), `UPDATE keep_jobs SET resume_release=?,wait_until=0,retry_at=0,due_at=0,revision=revision+1 WHERE id=?`, fedRecord(j, rows...), j.ID))
}

// fedRecord is the record of a job that is offered rows, and waited as j does.
func fedRecord(j keep.Job, rows ...core.Release) string {
	picks := []keep.Pick{}
	for _, r := range rows {
		p := keep.Pick{Version: 1, Source: r.IndexerID, Release: r.ID, Content: r.TorrentInfoHash(), Name: r.Name, Size: r.Size}
		if !r.PubDate.IsZero() {
			p.Posted = r.PubDate.UnixMilli()
		}
		if r.Target != nil {
			p.Target = string(must(json.Marshal(r.Target)))
		}
		picks = append(picks, p)
	}
	return string(must(json.Marshal(map[string]any{"fed": map[string]any{"picks": picks, "was": j.ResumeRelease, "wait": j.WaitUntil.UnixMilli(), "outcome": j.Outcome}})))
}

// A film that is out and waits for its next search gets what the feeds brought, and
// no source is asked for that. When it comes to nothing the next search is made when
// it would have been.
func TestFilmFromTheFeeds(t *testing.T) {
	rows := filmRows()
	rows[0].Name = "Paper.Harbour.2030.1080p.WEB.H264-GRP"
	begin := func(t *testing.T) (*filmRun, keep.Job) {
		w := newFilmRun(t)
		w.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { *w.searches++; return nil, nil }
		j := w.look(40 * day)
		if j.Outcome != keep.JobNoRelease || *w.searches != 1 {
			t.Fatalf("%+v, %d searches", j, *w.searches)
		}
		j.ResumeRelease = `{"v":1,"source":"s","release":"r","share_waits":3}`
		must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET resume_release=? WHERE id=?`, j.ResumeRelease, j.ID))
		w.offers(rows...)
		return w, j
	}
	asBefore := func(t *testing.T, w *filmRun, j, before keep.Job, sent ...string) {
		t.Helper()
		if j.ResumeRelease != before.ResumeRelease || j.Outcome != before.Outcome || !j.WaitUntil.Equal(before.WaitUntil) || *w.searches != 1 || !slices.Equal(w.sent, sent) {
			t.Fatalf("%+v, sent %v, %d searches", j, w.sent, *w.searches)
		}
		if w.look(7 * time.Hour); *w.searches != 2 {
			t.Errorf("%d searches at the next time", *w.searches)
		}
	}
	pending := debrid.KeepReceipt{Outcome: debrid.KeepPending, Sent: true, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}
	t.Run("an add", func(t *testing.T) {
		w, _ := begin(t)
		w.answer = func(debrid.KeepAdd) (debrid.KeepReceipt, error) { return pending, nil }
		if j := w.look(time.Minute); j.Outcome != keep.JobDownloading || !slices.Equal(w.sent, []string{"r000"}) || *w.searches != 1 {
			t.Fatalf("%+v, sent %v, %d searches", j, w.sent, *w.searches)
		}
	})
	t.Run("refused", func(t *testing.T) {
		w, before := begin(t)
		w.answer = func(debrid.KeepAdd) (debrid.KeepReceipt, error) {
			return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, debrid.ErrBlockedHash
		}
		j := w.look(time.Minute)
		if !keep.Spent(j.Attempts, "r000", rows[0].InfoHash) || !keep.Spent(j.Attempts, "r001", rows[1].InfoHash) {
			t.Errorf("it would be tried again: %+v", j.Attempts)
		}
		asBefore(t, w, j, before, "r000", "r001")
	})
	t.Run("the second after one that was sent", func(t *testing.T) {
		w, _ := begin(t)
		w.answer = func(q debrid.KeepAdd) (debrid.KeepReceipt, error) {
			if q.Release.ID == "r000" {
				return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, errors.New("no")
			}
			return pending, nil
		}
		if j := w.look(time.Minute); j.Outcome != keep.JobDownloading || !slices.Equal(w.sent, []string{"r000", "r001"}) || *w.searches != 1 {
			t.Fatalf("%+v, sent %v, %d searches", j, w.sent, *w.searches)
		}
	})
	t.Run("a full account", func(t *testing.T) {
		w, before := begin(t)
		w.answer = func(debrid.KeepAdd) (debrid.KeepReceipt, error) {
			return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, core.ErrDownloadLimit
		}
		j := w.look(time.Minute)
		if j.Adds != 0 || j.WaitAccountFP != "" {
			t.Errorf("%+v", j)
		}
		asBefore(t, w, j, before, "r000")
	})
	unfit := func(j keep.Job) (n int) {
		for _, a := range j.Attempts {
			if a.Outcome == keep.AttemptUnfit {
				n++
			}
		}
		return n
	}
	t.Run("nobody would take it any more", func(t *testing.T) {
		w, before := begin(t)
		w.Offered = func(context.Context, *core.Title, string, core.Release) ([]core.Release, error) { return nil, nil }
		j := w.look(time.Minute)
		if unfit(j) != len(rows) {
			t.Errorf("it is offered them again: %+v", j.Attempts)
		}
		asBefore(t, w, j, before)
	})
	for name, err := range map[string]error{"somebody plays": core.ErrWaitingForSlot, "its pace is used up": until(executionTime.Add(41*day), core.ErrWaitingForSlot), "it takes too long": context.DeadlineExceeded} {
		t.Run(name, func(t *testing.T) {
			w, before := begin(t)
			answer := func(debrid.KeepAdd) (debrid.KeepReceipt, error) {
				return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, err
			}
			w.answer = answer
			if j := w.look(time.Minute); unfit(j) != 0 || j.ResumeRelease != before.ResumeRelease || !j.WaitUntil.Equal(before.WaitUntil) {
				t.Fatalf("%+v", j)
			}
			w.answer, w.sent = func(debrid.KeepAdd) (debrid.KeepReceipt, error) { return pending, nil }, nil
			w.offers(rows...)
			if j := w.look(12 * time.Minute); j.Outcome != keep.JobDownloading || !slices.Equal(w.sent, []string{"r000"}) || *w.searches != 1 {
				t.Errorf("then %+v, sent %v, %d searches", j, w.sent, *w.searches)
			}
		})
	}
	t.Run("its home release is later now", func(t *testing.T) {
		w, before := begin(t)
		film := filmIn(executionTime.Add(-10*day), w.now.Add(30*day))
		title := w.Title
		w.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return &film, nil }
		j := w.look(time.Minute)
		if w.Title = title; unfit(j) != 0 {
			t.Errorf("that says nothing of them: %+v", j.Attempts)
		}
		asBefore(t, w, j, before)
	})
	t.Run("its account cannot be read", func(t *testing.T) {
		w, before := begin(t)
		read := w.Inventories
		w.Inventories = func(ctx context.Context) []debrid.KeepInventory {
			a := read(ctx)[0]
			a.Err = errors.New("not now")
			return []debrid.KeepInventory{a}
		}
		j := w.look(time.Minute)
		w.Inventories = read
		asBefore(t, w, j, before)
	})
}

// What Keep takes from the feeds: all a search would find once there is one, and
// before that a dated home release from 14 days before the home date.
func TestFilmFed(t *testing.T) {
	now := executionTime
	at := func(days int) time.Time { return now.Add(time.Duration(days) * day) }
	never := time.Time{}
	show, soon := episode, episode
	show.Released, soon.Released = at(-1), at(1)
	const web, undated, stale, cam, odd = "web", "undated", "stale", "cam", "odd"
	rows := map[string]core.Release{
		web:     {Name: "Paper.Harbour.2030.1080p.WEB-DL.H264-GRP", PubDate: now},
		undated: {Name: "Paper.Harbour.2030.1080p.WEB-DL.H264-GRP"},
		stale:   {Name: "Paper.Harbour.2030.1080p.WEB-DL.H264-GRP", PubDate: at(-30)},
		cam:     {Name: "Paper.Harbour.2030.HDCAM.x264-GRP", PubDate: now},
		odd:     {Name: "Paper.Harbour.2030.1080p.x264-GRP", PubDate: now},
	}
	all := []string{cam, odd, stale, undated, web}
	for _, tc := range []struct {
		name  string
		title core.Title
		rules HomeRules
		since time.Time
		takes []string
	}{
		{"15 days before", filmIn(at(-60), at(15)), HomeRules{}, never, nil},
		{"14 days before", filmIn(at(-60), at(14)), HomeRules{}, now, []string{web}},
		{"the day before", filmIn(at(-60), at(1)), HomeRules{}, at(-13), []string{web}},
		{"out at home", filmIn(at(-60), at(-1)), HomeRules{}, at(-15), all},
		{"no home date", filmIn(at(-45), never), HomeRules{}, never, []string{stale, web}}, // the ranking judges since when
		{"no home date, seen", filmIn(at(-45), never), HomeRules{Seen: true}, never, []string{odd, stale, undated, web}},
		{"no date at all, seen", filmIn(never, never), HomeRules{Seen: true}, never, []string{odd, stale, undated, web}},
		{"no date at all", filmIn(never, never), HomeRules{}, never, nil},
		{"not in cinemas yet", filmIn(at(3), at(10)), HomeRules{}, never, nil},
		{"an episode that aired", show, HomeRules{}, never, all},
		{"an episode tomorrow", soon, HomeRules{}, never, nil},
	} {
		since, takes := SearchFrom(&tc.title, tc.rules, now).Fed()
		var got []string
		for _, name := range all {
			if takes != nil && takes(rows[name]) {
				got = append(got, name)
			}
		}
		if !since.Equal(tc.since) || !slices.Equal(got, tc.takes) {
			t.Errorf("%s: %v since %v", tc.name, got, since)
		}
	}
}

// A film that waits for its home release gets what a feed brought shortly before it,
// and waits on for the date if it comes to nothing. Nobody searches before that.
func TestFilmFromTheFeedsEarly(t *testing.T) {
	for _, tc := range []struct {
		name string
		home int // days from now
		sent int
		kept bool
	}{{"shortly before", 10, 1, true}, {"refused", 10, 1, false}, {"later than it was", 20, 0, false}} {
		w := newFilmRun(t)
		film := filmIn(executionTime.Add(-60*day), executionTime.Add(time.Duration(tc.home)*day))
		w.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return &film, nil }
		w.answer = func(debrid.KeepAdd) (debrid.KeepReceipt, error) {
			if tc.kept {
				return debrid.KeepReceipt{Outcome: debrid.KeepPending, Sent: true, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
			}
			return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, debrid.ErrBlockedHash
		}
		w.Offered = func(ctx context.Context, _ *core.Title, _ string, r core.Release) ([]core.Release, error) {
			if want := film.HomeReleased.AddDate(0, 0, -14); !core.HomeSince(ctx).Equal(want) || !r.PubDate.Equal(executionTime) {
				t.Errorf("%s: %+v judged with %v", tc.name, r, core.HomeSince(ctx))
			}
			return []core.Release{r}, nil
		}
		before := w.look(0)
		if before.Outcome != keep.JobUnreleased {
			t.Fatalf("%s: %+v", tc.name, before)
		}
		row := filmRows()[1]
		row.Name, row.PubDate = "Paper.Harbour.2030.1080p.WEB-DL.H264-GRP", executionTime
		w.offers(row)
		j := w.look(time.Minute)
		if len(w.sent) != tc.sent || *w.searches != 0 {
			t.Fatalf("%s: sent %v, %d searches", tc.name, w.sent, *w.searches)
		}
		if _, fed := j.Fed(); fed != tc.kept || tc.kept != (j.Outcome == keep.JobDownloading) || !tc.kept && (j.Outcome != keep.JobUnreleased || !j.WaitUntil.Equal(before.WaitUntil)) {
			t.Errorf("%s: %+v", tc.name, j)
		}
	}
}

// The job judges an offer by what the feed said of it, all the time that it carries it.
func TestOfferCarriesWhatTheFeedSaid(t *testing.T) {
	p := keep.Pick{Version: 1, Source: "s", Release: "r", Content: fixtureHash, Name: "Paper.Harbour.2025.FRENCH.1080p.WEB.H264-GRP", Size: 5, Private: true, Target: `{"reportedIds":{"tmdb":7}}`,
		Language: "fr", Audio: "german,english", Posted: executionTime.UnixMilli()}
	r := offered(p)
	if r.pick() != r {
		t.Errorf("%+v", r.pick())
	}
	if rel := r.release(); !slices.Equal(rel.Info.Languages, []string{"french", "german", "english"}) || !rel.PubDate.Equal(executionTime) || rel.SourceLanguage != "fr" ||
		!rel.Private || rel.Target.ReportedIDs.TMDB != 7 || rel.Info.Height != 1080 || rel.InfoHash != fixtureHash || rel.ID != "r" || rel.IndexerID != "s" || rel.Size != 5 {
		t.Errorf("%+v", rel)
	}
	p.Audio, p.Posted = "", 0
	if rel := offered(p).release(); !rel.PubDate.IsZero() {
		t.Errorf("%+v", rel)
	}
}
