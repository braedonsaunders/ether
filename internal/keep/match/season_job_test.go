package match

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/vault"
)

// seasonShow is a packShow whose show is kept, and searches for nothing.
type seasonShow struct {
	*packShow
	show keep.Keep
}

func newSeasonShow(t *testing.T, episodes, files int) *seasonShow {
	w := &seasonShow{packShow: newPackShow(t, episodes, files)}
	ctx := t.Context()
	w.show = must(w.Store.Add(ctx, keep.Keep{TitleKey: core.ShowKey(2), Scope: keep.ScopeShow, Profile: "HD"}, keep.Reason{Reason: "owner", Source: "9"}))
	list := core.EpisodeList{Show: core.ShowKey(2), Listed: true, Seasons: []core.ListedSeason{{Season: 1, Count: episodes, Whole: true}}}
	for i, key := range w.episodes {
		list.Episodes = append(list.Episodes, core.ListedEpisode{Key: key, Season: 1, Episode: i + 1, AirDate: executionTime.AddDate(-1, 0, i%300)})
	}
	if _, done, err := w.Store.ReconcileShow(ctx, w.show.ID, func(context.Context, core.RatingKey) (core.EpisodeList, error) { return list, nil }, 50); err != nil || !done {
		t.Fatal(done, err)
	}
	// The fixture keeps the second episode, with a job, for a person.
	two := w.of(2)
	for _, j := range must(w.Store.Jobs(ctx, two.ID)) {
		must(dbOf(w.Store).ExecContext(ctx, `UPDATE keep_jobs SET status='cancelled',due_at=NULL WHERE id=?`, j.ID))
	}
	must(dbOf(w.Store).ExecContext(ctx, `DELETE FROM keep_reasons WHERE keep_id=? AND reason='owner'`, two.ID))
	w.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
		t.Error("a search")
		return nil, nil
	}
	w.InstallID = "local"
	w.Claim = func(context.Context, string, string, string, string, string) (debrid.KeepClaim, bool, error) {
		return debrid.KeepClaim{}, false, nil
	}
	w.Download = func() bool { return true }
	w.Offered = func(_ context.Context, title *core.Title, profile string, rel core.Release) ([]core.Release, error) {
		if profile != "HD" || rel.Name != pack.Name || rel.IndexerID != "idx" {
			t.Errorf("offered %+v for %s", rel, profile)
		}
		rel.Target = &core.ReleaseTarget{Season: 1, Episode: title.Episode, PackID: "parent"}
		return []core.Release{rel}, nil
	}
	return w
}

func (w *seasonShow) of(ep int) keep.Keep {
	w.Helper()
	return must(w.Store.Find(w.Context(), core.EpisodeKey(2, 1, ep), keep.ScopeTitle, keep.AutoSlot))
}

// give gives an episode the season's job for the torrent hash.
func (w *seasonShow) give(ep int, hash string) keep.Job {
	w.Helper()
	return must(w.Store.AddJob(w.Context(), keep.Job{KeepID: w.of(ep).ID, Kind: keep.JobSeason, ResumeRelease: pickOf(packFor(ep, hash)).encode()}))
}

// answers has the account answer adds with outcome. It returns what was sent.
func (w *seasonShow) answers(outcome debrid.KeepOutcome, err error) *[]string {
	sent := &[]string{}
	w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		if outcome == "" {
			return debrid.KeepReceipt{}, err
		}
		check(w.T, q.Authorize(ctx, debrid.KeepDispatch{ProviderID: id, CredentialFP: id + " cred", InfoHash: q.Release.InfoHash, Purpose: q.Purpose, ClaimID: "claim", CachedOnly: !q.Download}))
		*sent = append(*sent, q.Release.InfoHash)
		r := debrid.KeepReceipt{Sent: true, Outcome: outcome, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}
		if outcome == debrid.KeepRejected || outcome == debrid.KeepFailed {
			r.ItemID = ""
		}
		return r, err
	}
	return sent
}

func (w *seasonShow) exclude(hash string, until time.Time) {
	w.Helper()
	must(dbOf(w.Store).ExecContext(w.Context(), `INSERT INTO keep_exclusions(account_fp,content_key,reason,until) VALUES('one user',?,'failed',?)`, hash, until.UnixMilli()))
}

// The job takes what is held, else adds its one release, and ends when that
// cannot be had. It waits only for a download or an account, and it never
// searches.
func TestSeasonJob(t *testing.T) {
	hash := rankedHash(3)
	unlisted := func(w *seasonShow) { w.account.Items = nil }
	week := executionTime.Add(7 * 24 * time.Hour)
	for _, tc := range []struct {
		name    string
		setup   func(w *seasonShow)
		outcome debrid.KeepOutcome
		err     error
		want    string // status and outcome
		sent    int
		note    string // the last attempt
		until   time.Time
	}{
		{name: "added", outcome: debrid.KeepReady, want: "done ", sent: 1, note: "arrived"},
		{name: "on the account already", setup: func(w *seasonShow) {
			w.account.Items = map[string][]debrid.KeepItem{hash: {{ID: "item", State: debrid.ObservedFinished}}}
		}, want: "done ", note: "matched"},
		{name: "downloading", outcome: debrid.KeepPending, want: "waiting downloading", sent: 1, note: "sent"},
		{name: "refused", outcome: debrid.KeepRejected, want: "failed no-release", sent: 1, note: "refused"},
		{name: "failed", outcome: debrid.KeepFailed, want: "failed no-release", sent: 1, note: "failed"},
		{name: "refused before it was sent", err: core.ErrReleaseRejected, want: "failed no-release", note: "refused"},
		{name: "its own file missing", setup: func(w *seasonShow) { w.files = []debrid.KeepFile{file(epFile(2)), file(epFile(3))} }, outcome: debrid.KeepReady, want: "waiting waiting", sent: 1},
		{name: "failed on the only account not long ago", setup: func(w *seasonShow) { w.exclude(hash, week) }, outcome: debrid.KeepReady, want: "failed no-release", note: "held", until: week},
		{name: "does not fit any more", setup: func(w *seasonShow) {
			w.Offered = func(context.Context, *core.Title, string, core.Release) ([]core.Release, error) { return nil, nil }
		}, want: "failed no-release", note: "unfit"},
		{name: "has another target now", setup: func(w *seasonShow) {
			w.Offered = func(_ context.Context, _ *core.Title, _ string, rel core.Release) ([]core.Release, error) {
				rel.Target = &core.ReleaseTarget{Season: 1, Episode: 5, PackID: "parent"}
				return []core.Release{rel}, nil
			}
		}, want: "failed no-release", note: "unfit"},
		{name: "dead", setup: func(w *seasonShow) {
			key := must(w.Vault.Put(w.Context(), vault.TorrentRecord(packFor(4, hash), []vault.TorrentFile{{Path: "f", Size: 1}}, nil)))
			check(w.T, w.Vault.MarkHealth(w.Context(), key, vault.HealthDead))
		}, want: "failed no-release", note: "refused"},
		{name: "not out", setup: func(w *seasonShow) {
			w.Title = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
				title := epTitle(key)
				title.Released = executionTime.AddDate(1, 0, 0)
				return title, nil
			}
		}, want: "failed no-release"},
		{name: "gone from the catalogue", setup: func(w *seasonShow) {
			w.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return nil, core.ErrNotFound }
		}, want: "failed no-release"},
		{name: "its key leads to another title", setup: func(w *seasonShow) {
			w.Title = func(context.Context, core.RatingKey) (*core.Title, error) {
				return epTitle(core.EpisodeKey(2, 1, 7)), nil
			}
		}, want: "failed no-release"},
		{name: "not known whether it fits", setup: func(w *seasonShow) {
			w.Offered = func(context.Context, *core.Title, string, core.Release) ([]core.Release, error) {
				return nil, core.ErrSourceUnavailable
			}
		}, want: "waiting waiting"},
		{name: "adds off", err: debrid.ErrKeepAddsOff, want: "waiting adds-off", note: "not-held"},
		{name: "the account full", outcome: debrid.KeepRejected, err: core.ErrDownloadLimit, want: "waiting waiting", sent: 1, note: "account-full"},
		{name: "the account cannot be read", setup: func(w *seasonShow) {
			w.account.Err = core.ErrWaitingForSlot
		}, want: "waiting waiting", note: "unreadable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newSeasonShow(t, 6, 6)
			unlisted(w)
			if tc.setup != nil {
				tc.setup(w)
			}
			sent := w.answers(tc.outcome, tc.err)
			start := w.give(4, hash)
			j := w.run(w.NewPass(), start)
			last := keep.Attempt{}
			if n := len(j.Attempts); n > 0 {
				last = j.Attempts[n-1]
			}
			if got := fmt.Sprint(j.Status, " ", j.Outcome); got != tc.want || len(*sent) != tc.sent || last.Outcome != tc.note {
				t.Fatalf("%q, sent %v, attempts %+v; want %q, %d, %q", got, *sent, j.Attempts, tc.want, tc.sent, tc.note)
			}
			if j.Status == keep.JobParked && len(must(w.Store.TitleDispatches(t.Context(), j.KeepID, j.TitleKey))) > 0 {
				// As after a restart: its add is open, so nothing is sent again.
				if j = w.run(w.NewPass(), j); j.Status == keep.JobFailed || len(*sent) != tc.sent {
					t.Errorf("then %+v, sent %v", j, *sent)
				}
			}
			if !keep.SamePick(start.ResumeRelease, j.ResumeRelease) {
				t.Errorf("its release was lost: %s", j.ResumeRelease)
			}
			b := w.binding(j)
			if bound := j.Status == keep.JobDone; bound != (b.HoldID != 0) || bound && (b.FilePath != epFile(4) || b.BoundBy != keep.BoundByMatch) {
				t.Errorf("binding %+v", b)
			}
			if tried, until := keep.TriedRelease(j); tried != (j.Status == keep.JobFailed && tc.note != "") || !until.Equal(tc.until) && tc.until != week || tc.until == week && until.Before(week) {
				t.Errorf("tried %t until %s", tried, until)
			}
			if warned, _, err := w.Store.Attention(t.Context()); err != nil || warned {
				t.Errorf("warns %t %v", warned, err)
			}
		})
	}
}

// A torrent another episode holds is taken before anything is ranked or sent.
func TestSeasonJobTakesWhatIsHeld(t *testing.T) {
	w := newSeasonShow(t, 6, 6)
	sent := w.answers(debrid.KeepReady, nil)
	if j := w.run(w.NewPass(), w.give(2, fixtureHash)); j.Status != keep.JobDone {
		t.Fatalf("lead %+v", j)
	}
	w.Offered = nil
	j := w.run(w.NewPass(), w.give(4, rankedHash(3)))
	if b := w.binding(j); j.Status != keep.JobDone || b.FilePath != epFile(4) || len(*sent) != 0 {
		t.Fatalf("job %+v, binding %+v, sent %v", j, b, *sent)
	}
}

// The torrent has no file for the lead. That ends the lead's job. The next
// episode finds the same torrent on the account and sends nothing.
func TestSeasonLeadWithoutItsFile(t *testing.T) {
	w := newSeasonShow(t, 6, 0)
	hash := rankedHash(3)
	w.files = []debrid.KeepFile{file(epFile(2)), file(epFile(3))}
	w.account.Items = nil
	sent := w.answers(debrid.KeepReady, nil)
	j := w.run(w.NewPass(), w.give(4, hash))
	w.account.Items = map[string][]debrid.KeepItem{hash: {{ID: "item", State: debrid.ObservedFinished}}}
	// The leader's reading shows the finished item, and hands it to the job.
	at := executionTime.Add(time.Hour)
	w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return at, nil })
	open := must(w.Store.TitleDispatches(t.Context(), j.KeepID, j.TitleKey))
	if len(open) != 1 {
		t.Fatalf("open %+v", open)
	}
	must(w.Store.SettleDispatch(t.Context(), keep.Settler{Node: "node"}, keep.Settlement{DispatchID: open[0].ID,
		Claim:   keep.Claim{State: keep.ClaimAcked, Origin: keep.ClaimOriginCreated, Proof: keep.ClaimProofStrong, KeepLane: true, ClaimID: open[0].ClaimID, InstallID: "local", ItemID: "item"},
		Reading: keep.Reading{State: keep.ReadComplete, At: at, Item: keep.ItemUsable, ItemID: "item"}}, runner.Continuation(runner.Result{})))
	j = w.run(w.NewPass(), must(w.Store.Job(t.Context(), j.ID)))
	if j.Status != keep.JobFailed || w.binding(j).HoldID != 0 {
		t.Fatalf("lead %+v", j)
	}
	if open := must(w.Store.TitleDispatches(t.Context(), j.KeepID, j.TitleKey)); len(open) != 0 {
		t.Fatalf("open %+v", open)
	}
	next := w.run(w.NewPass(), w.give(3, hash))
	if b := w.binding(next); next.Status != keep.JobDone || b.FilePath != epFile(3) || len(*sent) != 1 {
		t.Fatalf("job %+v, binding %+v, sent %v", next, b, *sent)
	}
}
