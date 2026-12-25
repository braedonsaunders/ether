package runner_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// postsWorld is a household with films from Usenet, one for each posting, and
// providers that lack what they are told to. Its time goes by while the loop sleeps.
type postsWorld struct {
	*testing.T
	db    *sql.DB
	store *keep.Store
	vault vault.Store
	now   time.Time
	set   string
}

func newPostsWorld(t *testing.T, films int) *postsWorld {
	ctx, db := t.Context(), store.OpenTest(t)
	w := &postsWorld{T: t, db: db, store: keep.NewStore(db, nil), now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), set: "set"}
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	w.store.SetDatabaseClock(func(context.Context) (time.Time, error) { return w.now, nil })
	var err error
	w.vault, err = vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db, NeededFiles: w.store.NZBFiles})
	ok(err)
	_, err = db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS resolver_pins(rating_key BIGINT PRIMARY KEY, release_id TEXT NOT NULL, release_json TEXT NOT NULL,
 pinned_at BIGINT NOT NULL, last_status TEXT NOT NULL DEFAULT '', fallback INTEGER NOT NULL DEFAULT 0)`)
	ok(err)
	for i := range films {
		doc := fmt.Sprintf(`<nzb><file subject="post" poster="A" date="1700000000"><groups><group>g</group></groups><segments><segment bytes="512" number="1">a@%d</segment></segments></file></nzb>`, i)
		id := fmt.Sprint(i)
		key, err := w.vault.Put(ctx, vault.PutRequest{NZB: []byte(doc), Release: core.Release{ID: id, IndexerID: "news", Name: "Film." + id}})
		ok(err)
		ok(w.vault.SetLayout(ctx, key, vault.Layout{Container: "raw", Members: []vault.Member{{Name: "f.mkv", Size: 9, Stored: true, Extents: []vault.Extent{{Size: 9}}}}}))
		k, err := w.store.Add(ctx, keep.Keep{TitleKey: core.MovieKey(int64(i + 1))}, keep.Reason{Reason: "owner"})
		ok(err)
		j, err := w.store.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd})
		ok(err)
		b := keep.Binding{FilePath: "f.mkv", FileSize: 9, BoundBy: keep.BoundByMatch}
		if !b.Verify(ctx, w.vault, key) {
			t.Fatal("not covered")
		}
		// All of them come due while the trouble lasts, one every few minutes.
		ok(w.store.Publish(ctx, j, keep.Hold{ReleaseID: id, Protocol: core.ProtocolUsenet, ContentKey: string(key), VaultKey: string(key), Name: "Film." + id},
			keep.Route{ProviderID: keep.UsenetProvider, AccountFP: w.set, ItemID: keep.NZBItem("f.mkv"), Origin: keep.OriginServed, Status: keep.RoutePresent,
				Selection: keep.Selection{Paths: []string{"f.mkv"}}, SeenAt: w.now, CheckedAt: w.now, CheckAgain: w.now.Add(time.Duration(i) * 3 * time.Minute)}, b))
	}
	return w
}

// run lets that much time go by. lacks reports whether the providers lack a posting
// now. It returns when each copy was lost.
func (w *postsWorld) run(d time.Duration, lacks func(id string, after time.Duration) bool) map[string]time.Duration {
	w.Helper()
	ctx, stop := context.WithCancel(w.Context())
	defer stop()
	began, lost := w.now, map[string]time.Duration{}
	s := match.Sources{Store: w.store, Vault: w.vault, Usenet: &match.Usenet{Set: func() string { return w.set }, Playing: func() bool { return false },
		Look: func(_ context.Context, rec *vault.Record, _ match.NZBAsk) (match.NZBAnswer, error) {
			got := match.NZBAnswer{CopyResult: core.CopyResult{Verdict: core.CopyOK, Asked: 1, Providers: w.set}}
			if lacks(rec.NZB.Files[0].Segments[0].MessageID[2:], w.now.Sub(began)) {
				got.Verdict, got.Article = core.CopyMissing, &keep.NZBArticle{Part: 1}
			}
			return got, nil
		}}}
	r := runner.Runner{Store: w.store, Enabled: func() bool { return true }, Checks: &runner.Checks{Set: s.Usenet.Set, Playing: s.Usenet.Playing,
		Look: func(ctx context.Context, _ *keep.Store, c keep.NZBCheck, set string) (keep.NZBResult, bool, error) {
			return s.CheckNZB(ctx, c, set)
		}}}
	runner.LoopChecks(ctx, r, func() time.Time { return w.now }, func(wait time.Duration) {
		page, err := w.store.Page(ctx, 0, 100, keep.Evidence{Configured: map[string]string{keep.UsenetProvider: w.set}})
		if err != nil {
			w.Error(err)
			stop()
		}
		for _, k := range page.Keeps {
			for _, r := range k.Rows[0].Routes {
				if _, known := lost[k.Rows[0].Hold.ReleaseID]; r.Status == keep.RouteGone && !known {
					lost[k.Rows[0].Hold.ReleaseID] = w.now.Sub(began)
				}
			}
		}
		if w.now = w.now.Add(wait); w.now.Sub(began) > d {
			stop()
		}
	})
	return lost
}

// Providers that lack everything for five hours lose nobody a copy, whichever posts
// have their turn meanwhile, and also when they are new. Only a post beside which
// nothing else is kept is taken at its word.
func TestOutageLosesNothing(t *testing.T) {
	for _, set := range []string{"set", "a new one", "the new one"} { // before the old one in the index, and behind it
		for _, films := range []int{1, 2, 3, 20} {
			t.Run(fmt.Sprint(set, films), func(t *testing.T) {
				w := newPostsWorld(t, films)
				w.set = set
				lost := w.run(48*time.Hour, func(_ string, after time.Duration) bool { return after < 5*time.Hour })
				if films > 1 && len(lost) != 0 || films == 1 && len(lost) != 1 {
					t.Errorf("lost %v", lost)
				}
				page, err := w.store.Page(t.Context(), 0, 100, keep.Evidence{Configured: map[string]string{keep.UsenetProvider: w.set}})
				if err != nil || films > 1 && page.Counts[keep.State{Kind: keep.Ready}] != films {
					t.Errorf("%v %v", page.Counts, err)
				}
			})
		}
	}
}

func number(id string) (n int) {
	fmt.Sscan(id, &n)
	return n
}

// A post that is really gone is lost after an hour where others are there. If all
// that is kept is gone, nobody can tell that from an outage before a day is over.
func TestPostsThatAreGone(t *testing.T) {
	for _, tc := range []struct {
		films, gone int
		from, to    time.Duration
	}{{1, 1, time.Hour, 2 * time.Hour}, {2, 1, time.Hour, 2 * time.Hour}, {3, 1, time.Hour, 2 * time.Hour}, {20, 2, time.Hour, 2 * time.Hour}, {2, 2, 24 * time.Hour, 26 * time.Hour}} {
		w := newPostsWorld(t, tc.films)
		lost := w.run(48*time.Hour, func(id string, _ time.Duration) bool { return number(id) < tc.gone })
		if len(lost) != tc.gone {
			t.Errorf("%d of %d gone: lost %v", tc.gone, tc.films, lost)
		}
		for id, at := range lost {
			if number(id) >= tc.gone || at < tc.from || at > tc.to {
				t.Errorf("%d of %d gone: %s lost after %v", tc.gone, tc.films, id, at)
			}
		}
	}
}
