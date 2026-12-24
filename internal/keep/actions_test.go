package keep

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Retry replaces only a timed wait; every passive wait and every job that is
// working or finished is Search's.
func TestActionRetryable(t *testing.T) {
	timed := func(o JobOutcome) Job { return Job{Status: JobParked, Outcome: o, WaitUntil: testEpoch.Add(time.Hour)} }
	passive := func(o JobOutcome, park string) Job {
		return Job{Status: JobParked, Outcome: o, WaitUntil: Passive, Park: park}
	}
	for _, tc := range []struct {
		name string
		job  Job
		want bool
	}{
		{"queued", Job{Status: JobQueued}, false},
		{"running", Job{Status: JobRunning}, false},
		{"backoff", timed(JobWaiting), true},
		{"slot", Job{Status: JobParked, Outcome: JobWaiting, Reason: ReasonWaitingForSlot, WaitUntil: testEpoch}, true},
		{"awaiting add", Job{Status: JobParked, Outcome: JobWaiting, Reason: ReasonAwaitingAdd, WaitUntil: testEpoch}, true},
		{"no release", timed(JobNoRelease), true},
		{"adds off", timed(JobAddsOff), true},
		{"unreleased", timed(JobUnreleased), true},
		{"exhausted, adds left", timed(JobExhausted), true},
		{"downloading", timed(JobDownloading), true},
		{"waited too long", timed(JobWaitedTooLong), true},
		{"unverified", passive(JobWaiting, ParkEvidence), false},
		{"selection stopped", passive(JobSelectionStopped, ParkEvidence), false},
		{"permanent", passive(JobWaiting, ParkPermanent), false},
		{"done", Job{Status: JobDone}, false},
		{"exhausted, cap spent", Job{Status: JobFailed, Outcome: JobExhausted}, false},
		{"cancelled", Job{Status: JobCancelled}, false},
	} {
		if got := Retryable(tc.job); got != tc.want {
			t.Errorf("%s: Retryable = %v", tc.name, got)
		}
	}
}

// Each action supersedes the title's job with a new job in a fresh batch, or
// refuses: busy while a job works or an add is open, not eligible for a
// Retry without a timed wait.
func TestActionAct(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	svc := wishes(s)
	manager := actor(2, "sources.manage")
	n := int64(0)
	kept := func(setup func(j Job)) (core.RatingKey, Job) {
		t.Helper()
		n++
		k := must(s.add(ctx, Keep{TitleKey: core.MovieKey(n)}, owner, "press"))
		j := must(s.Jobs(ctx, k.ID))[0]
		if setup != nil {
			setup(j)
		}
		return k.TitleKey, must(s.Job(ctx, j.ID))
	}
	set := func(status JobStatus, outcome JobOutcome, park string, until time.Time) func(Job) {
		return func(j Job) {
			must(db.ExecContext(ctx, `UPDATE keep_jobs SET status=?,outcome=?,park=?,wait_until=?,owner_node=CASE WHEN ?='running' THEN 'a' ELSE '' END WHERE id=?`,
				status, outcome, park, ms(until), status, j.ID))
		}
	}
	timed := set(JobParked, JobNoRelease, "", testEpoch.Add(6*time.Hour))
	evidence := set(JobParked, JobWaiting, ParkEvidence, Passive)
	open := func(j Job) {
		must(db.ExecContext(ctx, `UPDATE keep_jobs SET status='running',owner_node='a',lease_until=? WHERE id=?`, ms(testEpoch.Add(time.Minute)), j.ID))
		must(s.BeginDispatch(ctx, dispatchFor(j, j.TitleKey.String(), hashA)))
		timed(j)
	}
	wakes := 0
	s.OnChange(func(context.Context) { wakes++ })
	for _, tc := range []struct {
		name   string
		setup  func(Job)
		action Action
		want   error
		fresh  bool // the old job is superseded rather than ended
	}{
		{"retry queued", nil, ActionRetry, ErrBusy, false},
		{"search queued", nil, ActionSearch, ErrBusy, false},
		{"search running", set(JobRunning, JobLooking, "", time.Time{}), ActionSearch, ErrBusy, false},
		{"retry timed", timed, ActionRetry, nil, true},
		{"search timed", timed, ActionSearch, nil, true},
		{"retry passive", evidence, ActionRetry, ErrNotEligible, false},
		{"search passive", evidence, ActionSearch, nil, true},
		{"retry done", set(JobDone, JobNone, "", time.Time{}), ActionRetry, ErrNotEligible, false},
		{"search done", set(JobDone, JobNone, "", time.Time{}), ActionSearch, nil, false},
		{"search failed", set(JobFailed, JobExhausted, "", time.Time{}), ActionSearch, nil, false},
		{"retry open add", open, ActionRetry, ErrBusy, false},
		{"search open add", open, ActionSearch, ErrBusy, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, before := kept(tc.setup)
			if _, err := svc.Act(ctx, actor(3, "sources.view"), key, tc.action); !errors.Is(err, ErrForbidden) {
				t.Fatalf("viewer: %v", err)
			}
			woke := wakes
			batch, err := svc.Act(ctx, manager, key, tc.action)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			jobs := must(s.Jobs(ctx, before.KeepID))
			old := jobs[0]
			if tc.want != nil {
				if len(jobs) != 1 || old.Revision != before.Revision || wakes != woke {
					t.Fatalf("a refusal changed the jobs: %+v", jobs)
				}
				return
			}
			next := jobs[len(jobs)-1]
			if len(jobs) != 2 || next.Batch != batch || batch == before.Batch || batch == "" || next.Kind != JobRetry || next.Status != JobQueued || wakes != woke+1 {
				t.Fatalf("replacement %+v from %+v (batch %q, wakes %d)", next, before, batch, wakes-woke)
			}
			if tc.fresh != (old.Status == JobCancelled) || !tc.fresh && old.Revision != before.Revision {
				t.Fatalf("old job %+v", old)
			}
		})
	}
	for _, key := range []core.RatingKey{core.MovieKey(99), core.ShowKey(1)} {
		if _, err := svc.Act(ctx, manager, key, ActionSearch); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%v: %v", key, err)
		}
	}
}

// A Retry of a title stopped at the file selection of its own open add goes
// on with that job and has the add read soon, where asking again can change
// something: the account refused, or the title tries again at a time. A file
// the provider blocks has nothing to retry until the block ends. For any
// other stop, and for a Search, the open add keeps the title busy.
func TestActionRetryAtAStoppedSelection(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	svc := wishes(s)
	manager := actor(2, "sources.manage")
	n := int64(7100)
	for reason, rule := range stopRules {
		for _, action := range []Action{ActionRetry, ActionSearch} {
			for _, since := range []time.Duration{time.Second, time.Hour} { // since the last selection
				t.Run(fmt.Sprintf("%s, %s, %v", reason, action, since), func(t *testing.T) {
					n++
					clock.db = testEpoch
					j, d := openAdd(t, s, clock, n)
					d = must(s.BindSelection(ctx, d.ID, "T1", []string{"1"}))
					var until time.Time
					if reason == StopBlocked {
						until = testEpoch.Add(7 * 24 * time.Hour)
					}
					due, _ := d.Stopped(reason, until, false, clock.db)
					j.StopSelection(reason, due)
					j = must(s.UpdateJob(ctx, j))
					_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET read_at=? WHERE dispatch_id=?`, ms(testEpoch.Add(24*time.Hour)), d.ID))
					clock.db = testEpoch.Add(since)
					batch, err := svc.Act(ctx, manager, j.TitleKey, action)
					jobs := must(s.Jobs(ctx, j.KeepID))
					row, open := openRow(t, db, d.ID)
					if action != ActionRetry || reason == StopBlocked || rule != StopOnAccount && rule != StopRepeats {
						refused := ErrBusy
						if action == ActionRetry && reason == StopBlocked {
							refused = ErrNotEligible
						}
						if !errors.Is(err, refused) || len(jobs) != 1 || jobs[0].Revision != j.Revision || !row.ReadAt.Equal(testEpoch.Add(24*time.Hour)) {
							t.Fatalf("%v: jobs %+v, row %+v", err, jobs, row)
						}
						return
					}
					// Not before a reading can tell what the last selection did.
					want := testEpoch.Add(DispatchSendBound + DispatchReadAfter)
					if clock.db.After(want) {
						want = clock.db
					}
					if err != nil || len(jobs) != 1 || batch != jobs[0].Batch || jobs[0].SelectionStop != "" || jobs[0].Park != "" || jobs[0].Status != JobParked || !jobs[0].WaitUntil.Equal(want) || !open || !row.ReadAt.Equal(want) {
						t.Fatalf("%v: jobs %+v, row %+v, want both due at %v", err, jobs, row, want)
					}
				})
			}
		}
	}
}

// Unkeep removes only the caller's reason and says whether someone else
// still keeps the title; a caller without a reason gets ErrNotFound.
func TestActionUnkeepTitle(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	svc := wishes(s)
	one, two := Principal{Owner: true, ID: 1}, actor(2, "sources.manage")
	movie := core.MovieKey(3)
	k := must(svc.Keep(ctx, one, movie))
	must(svc.Keep(ctx, two, movie))
	if _, err := svc.UnkeepTitle(ctx, actor(2, "sources.view"), movie); !errors.Is(err, ErrForbidden) {
		t.Fatal(err)
	}
	if still := must(svc.UnkeepTitle(ctx, two, movie)); !still {
		t.Fatal("the other keeper was not reported")
	}
	if _, err := svc.UnkeepTitle(ctx, two, movie); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second unkeep: %v", err)
	}
	if got := must(s.Reasons(ctx, k.ID)); !slices.Equal(got, []Reason{{"owner", "1"}}) {
		t.Fatal(got)
	}
	if still := must(svc.UnkeepTitle(ctx, one, movie)); still {
		t.Fatal("last reason reported as still kept")
	}
	if _, err := s.Get(ctx, k.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("keep left: %v", err)
	}
	if _, err := svc.UnkeepTitle(ctx, one, movie); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

// One title and the attention cards read as the list does: the keep's
// settings and reasons with its rows, and whether a strict pin names the
// bound release.
func TestActionTitleAndAttention(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	svc := wishes(s)
	one, two := Principal{Owner: true, ID: 1}, actor(2, "sources.manage")
	viewer := actor(3, "sources.view")
	// The tables the evidence joins, as the resolver and the vault create them.
	must(vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db}))
	must(db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS resolver_pins(rating_key BIGINT PRIMARY KEY, release_id TEXT NOT NULL, release_json TEXT NOT NULL,
 pinned_at BIGINT NOT NULL, last_status TEXT NOT NULL DEFAULT '', fallback INTEGER NOT NULL DEFAULT 0)`))
	film := must(svc.Keep(ctx, one, core.MovieKey(1)))
	other := must(svc.Keep(ctx, two, core.MovieKey(2)))
	must(svc.Keep(ctx, one, core.MovieKey(2)))
	e := Evidence{Configured: map[string]string{}}
	page := must(svc.Title(ctx, viewer, core.MovieKey(2), e))
	if len(page.Keeps) != 1 || page.Keeps[0].ID != other.ID || page.Keeps[0].Profile != "tv" && page.Keeps[0].Profile != "home" || len(page.Keeps[0].Rows) != 1 || len(page.Keeps[0].Reasons) != 2 {
		t.Fatalf("title %+v", page)
	}
	if mine, others := two.Mine(page.Keeps[0].Reasons); !mine || !others {
		t.Fatal("mine", mine, others)
	}
	if _, err := svc.Title(ctx, viewer, core.MovieKey(9), e); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := svc.Title(ctx, Principal{}, core.MovieKey(1), e); !errors.Is(err, ErrForbidden) {
		t.Fatal(err)
	}
	// A strict pin on the bound release.
	h := must(s.PutHold(ctx, Hold{ReleaseID: "rel-1", Protocol: "torrent", ContentKey: hashA}))
	b := must(s.Bindings(ctx, film.ID))[0]
	b.HoldID, b.ReleaseID, b.BoundBy, b.FilePath = h.ID, "rel-1", BoundByMatch, "f.mkv"
	check(t, s.Bind(ctx, b))
	must(db.ExecContext(ctx, `INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,?,'{}',1)`, film.TitleKey, "rel-1"))
	row := must(svc.Title(ctx, viewer, film.TitleKey, e)).Keeps[0].Rows[0]
	if row.Pin != PinHeld || !row.PinMet {
		t.Fatalf("pin %v met %v", row.Pin, row.PinMet)
	}
	// The second film's job exhausts its adds: it needs attention.
	j := must(s.Jobs(ctx, other.ID))[0]
	j.Status, j.Outcome = JobFailed, JobExhausted
	must(s.UpdateJob(ctx, j))
	cards := must(svc.Attention(ctx, viewer, 0, 0, 10, e))
	if len(cards.Keeps) != 1 || cards.Keeps[0].ID != other.ID || cards.Keeps[0].Profile != other.Profile || cards.Keeps[0].TitleKey != other.TitleKey ||
		len(cards.Keeps[0].Reasons) != 2 || len(cards.Keeps[0].Rows) != 1 || cards.Keeps[0].Rows[0].State.Need != NeedNothingAdded {
		t.Fatalf("attention %+v", cards)
	}
	if next := must(svc.Attention(ctx, viewer, other.ID, other.TitleKey, 10, e)); len(next.Keeps) != 0 {
		t.Fatalf("after the last card %+v", next)
	}
	// Several cards keep their own keeps; a parked one carries its batch.
	// A show keep's warning episode is not a card of its own.
	var warned []Keep
	for _, key := range []core.RatingKey{core.MovieKey(3), core.MovieKey(4), core.MovieKey(5)} {
		k := must(svc.Keep(ctx, two, key))
		j := must(s.Jobs(ctx, k.ID))[0]
		j.Status, j.Outcome, j.WaitUntil, j.Park = JobParked, JobExhausted, Passive, ParkPermanent
		must(s.UpdateJob(ctx, j))
		warned = append(warned, k)
	}
	show := must(s.Add(ctx, Keep{TitleKey: core.ShowKey(6), Scope: ScopeShow}, owner))
	must(s.AddJob(ctx, Job{KeepID: show.ID, TitleKey: core.EpisodeKey(6, 1, 1), Kind: JobAdd, Status: JobFailed, Outcome: JobExhausted}))
	cards = must(svc.Attention(ctx, viewer, 0, 0, 10, e))
	if len(cards.Keeps) != 4 || cards.Keeps[0].ID != other.ID {
		t.Fatalf("cards %+v", cards.Keeps)
	}
	for i, k := range warned {
		c := cards.Keeps[i+1]
		if c.ID != k.ID || c.TitleKey != k.TitleKey || c.Profile != k.Profile || len(c.Reasons) != 1 || len(c.Rows) != 1 || cards.Batches[c.Rows[0].Active.Batch].Total != 1 {
			t.Fatalf("card %d %+v batches %v", i, c, cards.Batches)
		}
	}
	if len(cards.Batches) != 3 {
		t.Fatal(cards.Batches)
	}
	// Only the show's episode warns: nothing to list, no signal.
	alone, _, _ := newTestStore(t)
	show = must(alone.Add(ctx, Keep{TitleKey: core.ShowKey(6), Scope: ScopeShow}, owner))
	must(alone.AddJob(ctx, Job{KeepID: show.ID, TitleKey: core.EpisodeKey(6, 1, 1), Kind: JobAdd, Status: JobFailed, Outcome: JobExhausted}))
	if jobs, _, err := alone.Attention(ctx); err != nil || jobs || len(must(alone.AttentionPage(ctx, 0, 0, 10, e))) != 0 {
		t.Fatal("a show keep's warning listed", jobs, err)
	}
}

// Found reads only the fact settlement records; see match for the
// execution and settlement paths.
func TestActionFound(t *testing.T) {
	parked := Job{Status: JobParked, Outcome: JobWaiting, WaitUntil: testEpoch.Add(time.Hour)}
	with := func(f func(*Job)) Job { j := parked; f(&j); return j }
	for _, tc := range []struct {
		name string
		job  Job
		want bool
	}{
		{"recorded", with(func(j *Job) { j.Found = true }), true},
		{"not recorded", parked, false},
		{"awaiting add, not recorded", with(func(j *Job) { j.Reason = ReasonAwaitingAdd }), false},
		{"account wait, not recorded", with(func(j *Job) { j.WaitAccountFP = "acct" }), false},
		{"recorded, no release", with(func(j *Job) { j.Found, j.Outcome = true, JobNoRelease }), false},
		{"recorded, waited too long", with(func(j *Job) { j.Found, j.Outcome = true, JobWaitedTooLong }), false},
		{"recorded, running", with(func(j *Job) { j.Found, j.Status = true, JobRunning }), false},
	} {
		if got := Found(tc.job); got != tc.want {
			t.Errorf("%s: Found = %v", tc.name, got)
		}
	}
}

func TestActionSafeName(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"Film.2021.1080p.WEB-DL.x264", "Film.2021.1080p.WEB-DL.x264"},
		{"", ""},
		{"magnet:?xt=urn:btih:abc&dn=Film", HiddenName},
		{"Film https://user:secret@tracker.example/announce", HiddenName},
		{"Film [0123456789ABCDEF0123456789abcdef01234567]", HiddenName},
		{"0123456789abcdef0123456789abcdef01234567", HiddenName},
		{"Film\x1b[31m.2021", HiddenName},
		{"Film\n2021", HiddenName},
		{strings.Repeat("a", 513), HiddenName},
		{"Basic Paper Lanterns 1994 1080p BluRay x264-GRP", "Basic Paper Lanterns 1994 1080p BluRay x264-GRP"},
		{"Bearer of Small Lamps 2018 720p WEB-DL-GRP", "Bearer of Small Lamps 2018 720p WEB-DL-GRP"},
		{"Film.Title.2021.2160p.UHD.BluRay.x265-GROUP", "Film.Title.2021.2160p.UHD.BluRay.x265-GROUP"},
		{"THE.LONGEST.TITLE.IN.CAPITALS.EVER.2020.1080p", "THE.LONGEST.TITLE.IN.CAPITALS.EVER.2020.1080p"},
		{"Film urn:btih:ABCDEFGHIJKLMNOPQRSTUVWXYZ234567", HiddenName},
		{"Film ABCDEFGHIJKLMNOPQRSTUVWXYZ234567 1080p", HiddenName},
		{"Film user:secret@tracker.example.org 1080p", HiddenName},
		{"Film ftp://host/x", HiddenName},
		{"Film user:secret@192.0.2.1", HiddenName},
		{"Film //tracker.example/announce?passkey=secret", HiddenName},
		{"Film tracker?passkey=secret", HiddenName},
		{"Film.passkey=abc", HiddenName},
		{"Film.2021.1080p-apikey=0a1b2c", HiddenName},
		{"Film 2021 X-Auth-Token=abc", HiddenName},
		{"Film 2021 torrent_pass=abc", HiddenName},
		{"key=abc Film 2021", HiddenName},
		{"Film 2021 AuthKey=abc", HiddenName},
		{"Film.2021.rsskey=abc", HiddenName},
		{"Film 2021 torrentpass=abc", HiddenName},
		{"Film 2021 client_secret=abc", HiddenName},
		{"Film 2021 accesstoken=abc", HiddenName},
		{"Film 2021 password=abc", HiddenName},
		{"Film 2021 passwd=abc", HiddenName},
		{"Film 2021 (sig=abc)", HiddenName},
		{"Film 2021 sid=abc", HiddenName},
		{"Film 2021 cookie=abc", HiddenName},
		{"Design=Life.2021.1080p-GRP", "Design=Life.2021.1080p-GRP"},
		{"Monkey=King.2021.1080p-GRP", "Monkey=King.2021.1080p-GRP"},
		{"Passenger=57.2021.1080p-GRP", "Passenger=57.2021.1080p-GRP"},
		{"Trespass=2.2021.1080p-GRP", "Trespass=2.2021.1080p-GRP"},
		{"\u00c9key=2.2021.1080p-GRP", "\u00c9key=2.2021.1080p-GRP"},
		{"Film 1 + 1 = 2 2021 1080p-GRP", "Film 1 + 1 = 2 2021 1080p-GRP"},
		{"E=mc2.2021.1080p.WEB.H264-GRP", "E=mc2.2021.1080p.WEB.H264-GRP"},
		{"Two=One.2021.1080p.WEB.H264-GRP", "Two=One.2021.1080p.WEB.H264-GRP"},
		{"The.Secret.Key.2021.x=y-GRP", "The.Secret.Key.2021.x=y-GRP"},
		{"Pike & Lantern 1993 1080p WEB-DL-GRP", "Pike & Lantern 1993 1080p WEB-DL-GRP"},
		{"Which Way Now? 2022 2160p WEB-DL-GRP", "Which Way Now? 2022 2160p WEB-DL-GRP"},
	} {
		if got := SafeName(tc.name); got != tc.want {
			t.Errorf("%q: %q", tc.name, got)
		}
	}
}
