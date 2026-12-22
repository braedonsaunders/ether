package match

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// A title marked because nothing proves its copy takes the same copy again
// when the next search finds the title's file in it: from the account, with
// nothing added. Until then it keeps the file it had.
func TestMarkedTitleTakesTheHeldCopy(t *testing.T) {
	ctx := t.Context()
	s, j := fixture(t)
	s.Inventories = func(context.Context) []debrid.KeepInventory {
		return []debrid.KeepInventory{{ProviderID: "one", CredentialFP: "cred", Fingerprint: "a", Items: map[string][]debrid.KeepItem{fixtureHash: {{ID: "item"}}},
			Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
				return []debrid.KeepFile{file("Signal.S01E01.mkv"), file(member)}, nil
			}}}
	}
	story := episode
	story.IDs.TMDB = 5
	s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { t := story; return &t, nil }
	s.Search = func(_ context.Context, t *core.Title, _ string) ([]core.Release, error) {
		r := pack
		r.Target = &core.ReleaseTarget{Season: t.Season, Episode: t.Episode, PackID: "parent"}
		return []core.Release{r}, nil
	}
	run := func(j keep.Job) keep.Binding {
		t.Helper()
		j = leaseJob(t, s, j)
		r := s.NewPass().Run(ctx, j)
		if r.Verdict != runner.Matched || j.Adds != 0 { // the sources have no way to add
			t.Fatalf("%+v", r)
		}
		defer r.Release()
		check(t, r.Publish(ctx, s.Store, j))
		return must(s.Store.Bindings(ctx, j.KeepID))[0]
	}
	before := run(j)
	j = must(s.Store.Job(ctx, j.ID))
	j.Status = keep.JobDone
	must(s.Store.UpdateJob(ctx, j))

	// The key is another episode's now, which the pack has as its first, and
	// the kept one is nowhere.
	story.Episode, story.IDs.TMDB = 1, 77
	db, _ := testDBs.Load(s.Store)
	must(db.(*sql.DB).ExecContext(ctx, `UPDATE keep_bindings SET renumbered_revision=revision,renumbered_at=1`))
	b := must(s.Store.Bindings(ctx, j.KeepID))[0]
	if b.HoldID != before.HoldID || b.FilePath != before.FilePath {
		t.Fatalf("%+v", b)
	}
	// The owner presses Search.
	service, owner := keep.Service{Store: s.Store, CatalogTitle: s.Title}, keep.Principal{ID: 1, Owner: true}
	if _, err := service.Act(ctx, owner, episode.Key, keep.ActionRetry); !errors.Is(err, keep.ErrNotEligible) {
		t.Errorf("retry: %v", err)
	}
	must(service.Act(ctx, owner, episode.Key, keep.ActionSearch))
	jobs := must(s.Store.Jobs(ctx, j.KeepID))
	i := slices.IndexFunc(jobs, func(j keep.Job) bool { return j.Status == keep.JobQueued })
	if i < 0 {
		t.Fatalf("no job waits: %+v", jobs)
	}
	after := run(jobs[i])
	if after.HoldID != before.HoldID || after.FilePath != "Signal.S01E01.mkv" {
		t.Errorf("bound %+v, before %+v", after, before)
	}
}

// The key has become another episode's since the title was kept, under the
// same number. No job works for it, on none of its ways: not a search, not one
// that holds the answer already, not a pick, not a selection that waits. The
// row stays what it was, and once its episode is at the key again the job goes
// on.
func TestJobOfAnotherEpisode(t *testing.T) {
	ctx := t.Context()
	kept, other := episode, episode
	kept.IDs.TMDB, other.IDs.TMDB = 50, 99
	for _, way := range []string{"search", "cached answer", "pick", "pick of a row that does not know", "selection"} {
		t.Run(way, func(t *testing.T) {
			s, j := fixture(t)
			v, _ := testDBs.Load(s.Store)
			db := v.(*sql.DB)
			must(db.ExecContext(ctx, `UPDATE keep_bindings SET story='tmdb:50'`))
			now := kept
			s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { t := now; return &t, nil }
			searches := 0
			s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
				searches++
				return []core.Release{pack}, nil
			}
			s.Inventories = func(context.Context) []debrid.KeepInventory {
				return []debrid.KeepInventory{{ProviderID: "one", CredentialFP: "cred", Fingerprint: "a", Items: map[string][]debrid.KeepItem{fixtureHash: {{ID: "item"}}},
					Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
						return []debrid.KeepFile{file(member)}, nil
					}}}
			}
			s.ResumeSelection = func(context.Context, string, debrid.KeepResume) error {
				t.Error("a selection is sent")
				return nil
			}
			j = leaseJob(t, s, j)
			switch way {
			case "pick":
				j.Reason, j.ResumeRelease = keep.ReasonPicked, keep.Pick{Version: 1, Source: "s", Release: pack.ID, Content: fixtureHash, Target: "{}", Name: pack.Name}.Encode()
			case "pick of a row that does not know":
				must(db.ExecContext(ctx, `UPDATE keep_bindings SET story=''`))
				j.Reason, j.ResumeRelease = keep.ReasonPicked, keep.Pick{Version: 1, Source: "s", Release: pack.ID, Content: fixtureHash, Target: "{}", Name: pack.Name, Episode: "tmdb:50"}.Encode()
			case "selection":
				j.Adds = 1
				must(db.ExecContext(ctx, `INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,purpose,job_id,keep_id,title_key,claim_id,install_id,node,state,charged,authorized_at,read_at,updated_at) VALUES('d','one','realdebrid','a','cred',?,'add',?,?,?,'l','i','n','resume-ready',1,1,1,1)`,
					fixtureHash, j.ID, j.KeepID, int64(j.TitleKey)))
			}
			p := s.NewPass()
			if way == "cached answer" {
				r := p.Run(ctx, j)
				if r.Verdict != runner.Matched {
					t.Fatalf("%+v", r)
				}
				r.Release()
				searches = 0
			}
			now = other
			r := p.Run(ctx, j)
			if r.Verdict != runner.Renumbered || r.Publish != nil || r.Settle != nil || r.Err != nil || searches != 0 {
				t.Fatalf("%+v after %d searches", r, searches)
			}
			var story string
			var hold int64
			check(t, db.QueryRowContext(ctx, `SELECT story,COALESCE(hold_id,0) FROM keep_bindings`).Scan(&story, &hold))
			if story != "tmdb:50" && way != "pick of a row that does not know" || hold != 0 {
				t.Errorf("about %q with copy %d", story, hold)
			}
			if way != "search" {
				return
			}
			now = kept
			r = p.Run(ctx, j)
			if r.Verdict != runner.Matched {
				t.Fatalf("%+v", r)
			}
			defer r.Release()
			// The row is for another by the time the file is bound: what was
			// judged for the one is no copy of the other.
			must(db.ExecContext(ctx, `UPDATE keep_bindings SET story='tmdb:99'`))
			if err := r.Publish(ctx, s.Store, j); !errors.Is(err, keep.ErrStale) {
				t.Errorf("bound for another: %v", err)
			}
			must(db.ExecContext(ctx, `UPDATE keep_bindings SET story='tmdb:50'`))
			check(t, r.Publish(ctx, s.Store, j))
			check(t, db.QueryRowContext(ctx, `SELECT story,COALESCE(hold_id,0) FROM keep_bindings`).Scan(&story, &hold))
			if story != "tmdb:50" || hold == 0 {
				t.Errorf("about %q with copy %d", story, hold)
			}
		})
	}
}
