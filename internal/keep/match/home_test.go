package match

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

const day = 24 * time.Hour

func filmIn(cinema, home time.Time) core.Title {
	return core.Title{Key: core.MovieKey(7), Type: core.TypeMovie, Title: "Paper Harbour", Released: cinema, HomeReleaseChecked: true, HomeReleased: home}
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
	cam, web, odd := TakeNever, TakeRanked, TakeRanked
	for _, tc := range []struct {
		name          string
		title         core.Title
		rules         HomeRules
		search        bool
		from, date    time.Time
		cam, web, odd Taking
	}{
		{"home date passed", filmIn(at(-60), at(-1)), HomeRules{}, true, never, never, TakeRanked, TakeEarly, odd},
		{"home date today", filmIn(at(-60), now), HomeRules{}, true, never, never, TakeRanked, TakeEarly, odd},
		{"home date tomorrow", filmIn(at(-60), at(1)), HomeRules{}, false, at(1), at(1), cam, TakeEarly, odd},
		{"14 days before it", filmIn(at(-60), at(14)), HomeRules{}, false, at(14), at(14), cam, TakeEarly, odd},
		{"15 days before it", filmIn(at(-60), at(15)), HomeRules{}, false, at(15), at(15), cam, web, odd},
		{"home date after the window", filmIn(at(-150), at(21)), HomeRules{}, false, at(21), at(21), cam, web, odd},
		{"later by the owner's offset", filmIn(at(-60), at(-1)), HomeRules{OffsetDays: 7}, false, at(6), at(-1), TakeRanked, TakeEarly, odd},
		{"earlier by it", filmIn(at(-60), at(5)), HomeRules{OffsetDays: -7}, true, never, never, cam, TakeEarly, odd},
		{"no home date", filmIn(at(-10), never), HomeRules{}, false, at(110), never, cam, web, odd},
		{"no home date, never asked for", unchecked, HomeRules{}, false, at(110), never, cam, web, odd},
		{"no home date, the window over", filmIn(at(-150), never), HomeRules{}, true, never, never, TakeRanked, web, odd},
		{"1985, a new edition next March", filmIn(time.Date(1985, 6, 1, 0, 0, 0, 0, time.UTC), at(90)), HomeRules{}, true, never, never, TakeRanked, TakeEarly, odd},
		{"13 months ago, a home date ahead", filmIn(now.AddDate(0, -13, 0), at(30)), HomeRules{}, true, never, never, TakeRanked, TakeEarly, odd},
		{"no date at all", filmIn(never, never), HomeRules{}, true, never, never, TakeRanked, web, odd},
		{"not in cinemas yet", filmIn(at(3), at(90)), HomeRules{Mode: config.ModeImmediate, Seen: true, Pinned: true}, false, at(3), never, cam, TakeNever, TakeNever},
		{"mode immediate", filmIn(at(-10), at(30)), HomeRules{Mode: config.ModeImmediate}, true, at(30), at(30), cam, web, odd},
		{"mode playable", filmIn(at(-10), at(30)), HomeRules{Mode: config.ModePlayable}, false, at(30), at(30), cam, web, odd},
		{"seen", filmIn(at(-10), at(30)), HomeRules{Seen: true}, true, at(30), at(30), cam, web, odd},
		{"pinned", filmIn(at(-10), never), HomeRules{Pinned: true}, true, at(110), never, cam, web, odd},
		{"the owner's own title", manual, HomeRules{}, true, never, never, TakeRanked, web, odd},
		{"a local film", local, HomeRules{}, true, never, never, TakeRanked, web, odd},
		{"an episode", show, HomeRules{}, true, never, never, TakeRanked, web, odd},
		{"an episode tomorrow", soon, HomeRules{}, false, at(1), never, cam, TakeNever, TakeNever},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := SearchFrom(&tc.title, tc.rules, now)
			if f.Search != tc.search || !f.From.Equal(tc.from) || !f.Date.Equal(tc.date) {
				t.Errorf("got %+v", f)
			}
			for _, r := range []struct {
				name string
				want Taking
			}{
				{"Paper.Harbour.2030.1080p.HDCAM.x264-GRP", tc.cam}, {"Paper.Harbour.2030.1080p.TELESYNC.x264-GRP", tc.cam},
				{"Paper.Harbour.2030.WORKPRINT.x264-GRP", tc.cam}, {"Paper.Harbour.2030.DVDSCR.x264-GRP", tc.cam},
				{"Paper.Harbour.2030.1080p.WEB-DL.H264-GRP", tc.web}, {"Paper.Harbour.2030.1080p.BluRay.x264-GRP", tc.web}, {"Paper.Harbour.2030.2160p.BluRay.REMUX.HEVC-GRP", tc.web},
				{"Paper.Harbour.2030.1080p.x264-GRP", tc.odd},
			} {
				if got := f.Takes(core.Release{Name: r.name}); got != r.want {
					t.Errorf("%s: %d, want %d", r.name, got, r.want)
				}
			}
			// The source says what the name does not.
			if got := f.Takes(core.Release{Name: "Paper.Harbour.2030.1080p.WEB-DL", Info: core.ReleaseInfo{Source: core.SourceCam}}); (got == TakeNever) != (tc.cam == TakeNever) {
				t.Errorf("said to be a cam: %d", got)
			}
		})
	}
}

// A copy posted long before the home release is not believed later either.
func TestTakesByPostingDate(t *testing.T) {
	now := executionTime
	r := core.Release{Name: "Paper.Harbour.2030.1080p.WEB-DL.H264-GRP"}
	for _, tc := range []struct {
		posted, home time.Duration
		want         Taking
	}{{-3 * day, 2 * day, TakeEarly}, {-20 * day, 2 * day, TakeRanked}, {-20 * day, -10 * day, TakeEarly}, {-40 * day, -10 * day, TakeRanked}} {
		title := filmIn(now.Add(-60*day), now.Add(tc.home))
		r.PubDate = now.Add(tc.posted)
		if got := SearchFrom(&title, HomeRules{}, now).Takes(r); got != tc.want {
			t.Errorf("%+v: %d", tc, got)
		}
	}
	old := filmIn(now.AddDate(-40, 0, 0), now.Add(90*day))
	if r.PubDate = now.AddDate(-5, 0, 0); SearchFrom(&old, HomeRules{}, now).Takes(r) != TakeEarly {
		t.Error("an old film's release is not believed")
	}
	old = filmIn(now.AddDate(-5, -2, 0), now.AddDate(-5, 2, 0))
	if SearchFrom(&old, HomeRules{}, now).Takes(r) != TakeRanked {
		t.Error("one posted in cinema days is believed since the film is old")
	}
}

// What a person asked for lasts until a look has had its answer.
func TestPressed(t *testing.T) {
	for _, tc := range []struct {
		name string
		job  keep.Job
		want bool
	}{
		{"keep", keep.Job{Kind: keep.JobAdd}, false},
		{"put back", keep.Job{Kind: keep.JobPutBack}, false},
		{"asked", keep.Job{Kind: keep.JobRetry}, true},
		{"a source did not answer", keep.Job{Kind: keep.JobRetry, Outcome: keep.JobWaiting}, true},
		{"behind a Play", keep.Job{Kind: keep.JobRetry, Outcome: keep.JobWaiting, Reason: keep.ReasonWaitingForSlot}, true},
		{"an account cannot be read", keep.Job{Kind: keep.JobRetry, Outcome: keep.JobWaiting, Reason: keep.ReasonAccountUnreadable}, true},
		{"downloading", keep.Job{Kind: keep.JobRetry, Outcome: keep.JobDownloading}, true},
		{"nothing found", keep.Job{Kind: keep.JobRetry, Outcome: keep.JobNoRelease}, false},
		{"adds off", keep.Job{Kind: keep.JobRetry, Outcome: keep.JobAddsOff}, false},
		{"all tried", keep.Job{Kind: keep.JobRetry, Outcome: keep.JobExhausted}, false},
		{"waits for the film", keep.Job{Kind: keep.JobRetry, Outcome: keep.JobUnreleased}, false},
		{"found, not added", keep.Job{Kind: keep.JobRetry, Outcome: keep.JobWaiting, Reason: keep.ReasonAwaitingAdd}, false},
		{"unverified", keep.Job{Kind: keep.JobRetry, Outcome: keep.JobWaiting, Reason: keep.ReasonUnverified}, false},
	} {
		if got := pressed(tc.job); got != tc.want {
			t.Errorf("%s: %v", tc.name, got)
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
	t.Run("asked for", func(t *testing.T) {
		s, j, searches := cinemaFilm(t, keep.JobRetry)
		if r := s.NewPass().Run(ctx, j); r.Verdict != runner.AwaitingAdd || *searches != 1 {
			t.Fatal(r, *searches)
		}
		j.Outcome = keep.JobNoRelease
		waits(t, s.NewPass().Run(ctx, j))
		if *searches != 1 {
			t.Fatal("searched again by itself")
		}
	})
	t.Run("rules unknown", func(t *testing.T) {
		s, j, searches := cinemaFilm(t, keep.JobAdd)
		s.Home = func(context.Context, *core.Title) (HomeRules, error) { return HomeRules{}, core.ErrSourceUnavailable }
		if r := s.NewPass().Run(ctx, j); r.Verdict != runner.Retry || r.Err == nil || *searches != 0 {
			t.Fatal(r)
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

// An add that is open goes on: the film does not wait for its home release.
func TestOpenAddOfFilmGoesOn(t *testing.T) {
	s, j, _ := cinemaFilm(t, keep.JobRetry)
	s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		check(t, authorize(ctx, id, q))
		return debrid.KeepReceipt{Outcome: debrid.KeepPending, Sent: true, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
	}
	r := s.NewPass().Run(t.Context(), j)
	j = settle(t, s, j, r)
	j.Kind = keep.JobAdd // as after a Keep press that took the job
	if r := s.NewPass().Run(t.Context(), leaseJob(t, s, j)); r.Verdict == runner.Unreleased {
		t.Fatalf("got %+v", r)
	}
}
