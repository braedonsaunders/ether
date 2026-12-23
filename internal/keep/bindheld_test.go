package keep

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/vault"
)

// heldShow is a show whose first episode holds torrent 1, with a file proven for
// each of the others.
func heldShow(t *testing.T, episodes int) (*showWorld, []Fill) {
	w := newShowWorld(t, Policy{All: true}, episodes)
	ctx := t.Context()
	must(vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: w.db}))
	w.pass(50)
	key := (&readyWorld{t: t, db: w.db}).descriptor(1, 7)
	h := must(w.s.PutHold(ctx, Hold{ReleaseID: "e1", Protocol: core.ProtocolTorrent, ContentKey: hashOf(1), VaultKey: key, Name: "Show.S01", Size: 9}))
	route := Route{ProviderID: "rd-1", AccountFP: "acct", ItemID: "T1", Origin: OriginAdded, Status: RoutePresent, Selection: Selection{Paths: []string{"e1"}}, SeenAt: testEpoch}
	route.HoldID = h.ID
	check(t, w.s.PutRoute(ctx, route))
	lead := w.find(sxe(1, 1))
	check(t, w.s.Bind(ctx, Binding{KeepID: lead.ID, KeepRevision: lead.Revision, TitleKey: lead.TitleKey, Revision: 1, HoldID: h.ID, BoundBy: BoundByAdd, FilePath: "e1"}))
	var ids []int64
	for n := 1; n <= episodes; n++ {
		ids = append(ids, w.find(sxe(1, n)).ID)
	}
	vacant := must(w.s.Vacancies(ctx, ids))
	if len(vacant) != episodes-1 {
		t.Fatalf("%d vacancies", len(vacant))
	}
	route.Origin, route.Selection = OriginMatched, Selection{All: true}
	var fills []Fill
	for _, v := range vacant {
		path := fmt.Sprint("e", v.TitleKey.Episode())
		fills = append(fills, Fill{Vacancy: v, Route: route, Binding: Binding{ReleaseID: path, FilePath: path, FileSize: 5, Story: v.About, proof: &torrentProof{key, path, 5, 7}}})
	}
	return w, fills
}

func fine() error { return nil }

// All are bound, a page in one transaction with one word to those who listen,
// and whose item it is stays as it was.
func TestBindHeld(t *testing.T) {
	w, fills := heldShow(t, 71)
	ctx := t.Context()
	var heard []string
	defer w.s.OnEvidence(func(_ context.Context, keys []string) {
		heard = append(heard, slices.DeleteFunc(slices.Clone(keys), func(k string) bool { return k[0] == 'h' })...)
	})()
	bound := must(w.s.BindHeld(ctx, w.show.ID, hashOf(1), fills, fine))
	if len(bound) != 70 || !slices.Equal(heard, []string{EvidenceShow(w.show.ID), EvidenceShow(w.show.ID)}) {
		t.Fatalf("%d bound, heard %v", len(bound), heard)
	}
	for n := 2; n <= 71; n++ {
		b := must(w.s.Bindings(ctx, w.find(sxe(1, n)).ID))[0]
		if b.HoldID == 0 || b.FilePath != fmt.Sprint("e", n) || b.ReleaseID != b.FilePath || b.BoundBy != BoundByMatch {
			t.Fatalf("episode %d: %+v", n, b)
		}
	}
	wantSaid(t, w.s, sxe(1, 9), "kept monitor", "tied match")
	if r := must(w.s.AllRoutes(ctx, 1)); len(r) != 1 || r[0].Origin != OriginAdded || !r[0].Selection.Covers("e71") {
		t.Errorf("routes %+v", r)
	}
	if again := must(w.s.BindHeld(ctx, w.show.ID, hashOf(1), fills, fine)); len(again) != 0 {
		t.Errorf("bound again %v", again)
	}
}

// What came between is left out, or everything is, and nothing is half done.
func TestBindHeldMeanwhile(t *testing.T) {
	job := func(j Job) func(*showWorld) {
		return func(w *showWorld) {
			j.KeepID = w.find(sxe(1, 3)).ID
			must(w.s.AddJob(w.t.Context(), j))
		}
	}
	boom := errors.New("cut")
	off := false
	for _, tc := range []struct {
		name   string
		change func(*showWorld)
		bound  int
		err    error
	}{
		{"nothing", func(*showWorld) {}, 4, nil},
		{"a job", job(Job{Kind: JobAdd}), 3, nil},
		{"a pick", job(Job{Kind: JobRetry, Reason: ReasonPicked, ResumeRelease: offered.Encode()}), 3, nil},
		{"a pick that failed", job(Job{Kind: JobRetry, Status: JobFailed, Reason: ReasonPicked, ResumeRelease: offered.Encode()}), 3, nil},
		{"a search that found nothing", job(Job{Kind: JobAdd, Status: JobFailed, Outcome: JobExhausted}), 4, nil},
		{"a copy", func(w *showWorld) { w.hold(sxe(1, 3)) }, 3, nil},
		{"another profile", func(w *showWorld) {
			k := w.find(sxe(1, 3))
			k.Profile = "4K"
			must(w.s.Update(w.t.Context(), k))
		}, 3, nil},
		{"its own off", func(w *showWorld) { w.choose(sxe(1, 3), choiceOff) }, 3, nil},
		{"a person's, and no more the show's", func(w *showWorld) {
			k := w.find(sxe(1, 3))
			w.exec(`INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES(?,?,?,0)`, k.ID, owner.Reason, owner.Source)
			w.exec(`DELETE FROM keep_reasons WHERE keep_id=? AND reason='monitor'`, k.ID)
		}, 3, nil},
		{"the show stopped", (*showWorld).stop, 0, nil},
		{"the show does nothing by itself", func(w *showWorld) { w.change(ShowEdit{Auto: &off}) }, 0, nil},
		{"the lead let go", func(w *showWorld) { w.exec(`UPDATE keep_bindings SET hold_id=NULL WHERE title_key=?`, sxe(1, 1)) }, 0, ErrStale},
		{"the item gone", func(w *showWorld) { w.exec(`UPDATE keep_routes SET status='gone'`) }, 0, ErrStale},
		{"the record rewritten", func(w *showWorld) { w.exec(`UPDATE vault_releases SET crc=8`) }, 0, ErrStale},
		{"the record dead", func(w *showWorld) { w.exec(`UPDATE vault_releases SET dead=1`) }, 0, ErrStale},
		{"cut before the commit", func(w *showWorld) {
			w.s.commit = func(tx *sql.Tx) error { _ = tx.Rollback(); return boom }
		}, 0, boom},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, fills := heldShow(t, 5)
			ctx := t.Context()
			tc.change(w)
			before := snapshot(t, w.db)
			bound, err := w.s.BindHeld(ctx, w.show.ID, hashOf(1), fills, fine)
			if len(bound) != tc.bound || !errors.Is(err, tc.err) || tc.err == nil && err != nil {
				t.Fatalf("bound %v, %v", bound, err)
			}
			if tc.bound == 0 && snapshot(t, w.db) != before {
				t.Error("something was written")
			}
			if tc.err == boom {
				w.s.commit = nil
				if again := must(w.s.BindHeld(ctx, w.show.ID, hashOf(1), fills, fine)); len(again) != 4 {
					t.Errorf("then bound %v", again)
				}
			}
		})
	}
	w, fills := heldShow(t, 3)
	if _, err := w.s.BindHeld(t.Context(), w.show.ID, hashOf(1), fills, func() error { return ErrStale }); !errors.Is(err, ErrStale) {
		t.Errorf("a private torrent chosen as public: %v", err)
	}
}

// Cut between two pages, the first stays bound and is reported; the next call
// binds the rest.
func TestBindHeldCutBetweenPages(t *testing.T) {
	w, fills := heldShow(t, 71)
	ctx := t.Context()
	boom, commits := errors.New("cut"), 0
	w.s.commit = func(tx *sql.Tx) error {
		if commits++; commits == 2 {
			_ = tx.Rollback()
			return boom
		}
		return tx.Commit()
	}
	bound, err := w.s.BindHeld(ctx, w.show.ID, hashOf(1), fills, fine)
	if !errors.Is(err, boom) || len(bound) != showPage {
		t.Fatalf("%d bound, %v", len(bound), err)
	}
	if rest := must(w.s.BindHeld(ctx, w.show.ID, hashOf(1), fills, fine)); len(rest) != 70-showPage {
		t.Fatalf("then %d bound", len(rest))
	}
	for n := 2; n <= 71; n++ {
		if b := must(w.s.Bindings(ctx, w.find(sxe(1, n)).ID))[0]; b.HoldID == 0 || b.Revision != 2 {
			t.Fatalf("episode %d: %+v", n, b)
		}
	}
}
