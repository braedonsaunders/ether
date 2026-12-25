package keep

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/core"
)

func actor(id int64, perms ...string) Principal {
	return Principal{ID: id, Role: admins.Role{Permissions: perms}}
}

func wishes(s *Store) Service {
	return Service{Store: s, ProfileFor: func(_ context.Context, id int64, key core.RatingKey) (string, error) {
		switch id {
		case 0:
			return "home", nil
		case 1:
			if key.Kind() == core.KindMovie {
				return "film", nil
			}
			return "tv", nil
		default:
			return "", nil
		}
	}}
}

func TestWish(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	svc := wishes(s)
	movie := core.MovieKey(3)
	viewer := actor(4, "sources.view")
	for _, a := range []Principal{{}, actor(0, "sources.manage"), actor(5, "library.manage"), viewer} {
		if _, err := svc.Keep(ctx, a, movie); !errors.Is(err, ErrForbidden) {
			t.Fatal(a, err)
		}
		if _, err := svc.Unkeep(ctx, a, 1); !errors.Is(err, ErrForbidden) {
			t.Fatal(a, err)
		}
		_, err := svc.List(ctx, a, 0, 10, Evidence{})
		if (a.ID == 4) != (err == nil) {
			t.Fatal(a, err)
		}
	}
	one, two := Principal{Owner: true, ID: 1}, actor(2, "sources.manage")
	k := must(svc.Keep(ctx, one, movie))
	j := must(s.Jobs(ctx, k.ID))[0]
	if k.Profile != "film" || j.Batch == "" || j.Kind != JobAdd || j.TitleKey != movie {
		t.Fatal(k, j)
	}
	repeat := svc
	repeat.ProfileFor = func(context.Context, int64, core.RatingKey) (string, error) { return "", errors.New("unavailable") }
	for _, p := range []Principal{one, two, two} {
		again := must(repeat.Keep(ctx, p, movie))
		if again.ID != k.ID || again.Revision != k.Revision || again.Profile != k.Profile {
			t.Fatal(again)
		}
	}
	if got := must(s.Reasons(ctx, k.ID)); !slices.Equal(got, []Reason{{"owner", "1"}, {"owner", "2"}}) {
		t.Fatal(got)
	}
	if jobs := must(s.Jobs(ctx, k.ID)); len(jobs) != 1 || jobs[0].Revision != j.Revision {
		t.Fatal(jobs)
	}
	// Unkeeping an absent reason twice must leave the other person's reason alone both times.
	for range 2 {
		if must(svc.Unkeep(ctx, two, k.ID)) {
			t.Fatal("removed another reason")
		}
	}
	if got := must(s.Reasons(ctx, k.ID)); !slices.Equal(got, []Reason{{"owner", "1"}}) {
		t.Fatal(got)
	}
	if !must(svc.Unkeep(ctx, one, k.ID)) || len(must(s.Jobs(ctx, k.ID))) != 0 {
		t.Fatal("wish survived")
	}
	if _, err := svc.Keep(ctx, one, core.SeasonKey(3, 1)); err == nil {
		t.Fatal("season")
	}
	ep := must(svc.Keep(ctx, two, core.EpisodeKey(4, 1, 1)))
	if ep.Profile != "home" || len(must(s.Jobs(ctx, ep.ID))) != 1 {
		t.Fatal(ep)
	}
	must(s.Add(ctx, ep, Reason{"request", "7"}))
	if must(svc.Unkeep(ctx, two, ep.ID)) {
		t.Fatal("deleted request")
	}
	// Reject the first job and verify the entire press rolls back.
	_, err := db.ExecContext(ctx, `DROP TABLE keep_jobs`)
	check(t, err)
	if _, err := svc.Keep(ctx, one, movie); err == nil {
		t.Fatal("job error ignored")
	}
	if _, err := s.Find(ctx, movie, ScopeTitle, AutoSlot); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestWishPage(t *testing.T) {
	s, _, _ := newTestStore(t)
	svc := wishes(s)
	ctx := t.Context()
	a := actor(1, "sources.manage")
	show := must(svc.Keep(ctx, a, core.ShowKey(9)))
	if show.Scope != ScopeShow || show.Profile != "tv" || len(must(s.Jobs(ctx, show.ID))) != 0 {
		t.Fatal(show)
	}
	ep := core.EpisodeKey(9, 1, 1)
	direct := must(svc.Keep(ctx, a, ep))
	j := must(s.Jobs(ctx, direct.ID))[0]
	var others []Job
	for n := 1; n <= 3; n++ {
		job := episodeJob(t, s, 9, n+1, Job{Batch: j.Batch})
		job.Status, job.Outcome = JobParked, JobWaiting
		job.Reason = []string{"", ReasonAwaitingAdd, ReasonPicked, ReasonAccountUnreadable}[n]
		others = append(others, must(s.UpdateJob(ctx, job)))
	}
	r := Route{ProviderID: "p", AccountFP: "current", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{Paths: []string{"file"}}, ItemID: "item"}
	check(t, s.Publish(ctx, j, Hold{ContentKey: "nzb:abc", VaultKey: "key"}, r, Binding{BoundBy: BoundByPick, FilePath: "file"}))
	j.Status = JobDone
	must(s.UpdateJob(ctx, j))
	must(svc.Keep(ctx, a, ep))
	e := Evidence{Accounts: map[string]string{"p": "current"}, Payload: func(h Hold, b Binding) bool { return h.VaultKey == "key" && b.FilePath == "file" }}
	// The page lists films and episodes, with the progress of the job
	// each row shows; a batch across several jobs is read on its own.
	page := must(svc.List(ctx, a, 0, 1, e))
	if len(page.Keeps) != 1 || page.Keeps[0].ID != direct.ID || len(page.Keeps[0].Rows) != 1 || page.Counts[State{Kind: Ready}] != 1 || page.Batches[j.Batch] != (Progress{Total: 1, Finished: 1}) {
		t.Fatal(page)
	}
	if must(s.BatchProgress(ctx, j.Batch)) != (Progress{Total: 4, Finished: 1}) || must(s.Job(ctx, others[0].ID)).Reason != ReasonAwaitingAdd {
		t.Fatal("the batch's jobs")
	}
	read := func() TitleRow { return must(svc.List(ctx, a, show.ID, 1, e)).Keeps[0].Rows[0] }
	row := read()
	if row.State.Kind != Ready || row.Active != nil || row.BoundBy != BoundByPick || len(row.Routes) != 1 {
		t.Fatal(row)
	}
	e.Pins = map[core.RatingKey]Pin{ep: PinUnavailable}
	if read().State.Need != NeedPinUnavailable {
		t.Fatal("pin")
	}
	e.Pins = nil
	e.Accounts["p"] = "new"
	if got := read(); got.State.Kind == Ready || len(got.Routes) != 0 {
		t.Fatal(got)
	}
	r.HoldID, r.AccountFP, r.Selection = row.HoldID, "new", Selection{Paths: []string{"other"}}
	check(t, s.PutRoute(ctx, r))
	if read().State.Kind == Ready {
		t.Fatal("coverage borrowed")
	}
	e.Accounts["p"] = "current"
	e.Payload = nil
	if read().State.Kind == Ready {
		t.Fatal("missing evidence")
	}
	if !must(svc.Unkeep(ctx, a, direct.ID)) || len(must(s.AllRoutes(ctx, row.HoldID))) != 2 {
		t.Fatal("lost routes")
	}
	if len(must(s.Page(ctx, others[2].KeepID, 10, e)).Keeps) != 0 {
		t.Fatal("empty page")
	}
}

// Hide the middle ID only from the opening query, as if it committed
// between reads in a caller's read-committed transaction.
type lateEntry struct {
	querier
	id int64
}

func (q lateEntry) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.HasPrefix(query, "SELECT id FROM keep_titles WHERE id>?") {
		query = strings.Replace(query, "WHERE id>?", "WHERE id<>? AND id>?", 1)
		args = append([]any{q.id}, args...)
	}
	return q.querier.QueryContext(ctx, query, args...)
}

// A page has the titles that its opening query saw, with all that belongs to each, and
// nothing of one that came after it.
func TestLatePageEntry(t *testing.T) {
	ctx := t.Context()
	s, _, _ := newTestStore(t)
	var ids []int64
	for i := int64(1); i <= 3; i++ {
		ids = append(ids, must(s.Add(ctx, Keep{TitleKey: core.MovieKey(i)}, owner)).ID)
	}
	s.db = lateEntry{s.db, ids[1]}
	var page Page
	check(t, s.readPage(ctx, &page, 0, 3, Evidence{}))
	if len(page.Keeps) != 2 || page.Keeps[0].ID != ids[0] || page.Keeps[1].ID != ids[2] {
		t.Fatalf("page %+v", page.Keeps)
	}
	for _, k := range page.Keeps {
		if len(k.Rows) != 1 || len(k.Reasons) != 1 {
			t.Errorf("%d has rows %+v and reasons %+v", k.ID, k.Rows, k.Reasons)
		}
	}
}
