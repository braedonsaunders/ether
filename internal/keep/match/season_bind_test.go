package match

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/vault"
)

// holds has the second episode hold the pack, and forgets what that took.
func (w *seasonShow) holds() {
	w.Helper()
	if j := w.run(w.NewPass(), w.give(2, fixtureHash)); j.Status != keep.JobDone {
		w.Fatalf("lead %+v", j)
	}
	clear(w.asked)
	w.lists = 0
}

func (w *seasonShow) bindAll(episodes int) (map[int]keep.Filled, error) {
	w.Helper()
	return w.bind(fixtureHash, episodes)
}

func (w *seasonShow) bind(hash string, episodes int) (map[int]keep.Filled, error) {
	w.Helper()
	var ids []int64
	for ep := 1; ep <= episodes; ep++ {
		ids = append(ids, w.of(ep).ID)
	}
	got, err := w.BindEpisodes(w.Context(), w.show.ID, keep.SeasonSeen{}, hash, ids)
	out := map[int]keep.Filled{}
	for i, id := range ids {
		out[i+1] = got[id]
	}
	return out, err
}

func count(got map[int]keep.Filled, want keep.Filled) (n int) {
	for _, f := range got {
		if f == want {
			n++
		}
	}
	return n
}

// A pack fills every episode with its own file, and its files are read once.
func TestBindEpisodes(t *testing.T) {
	for _, episodes := range []int{24, keep.BindMost} {
		t.Run(fmt.Sprint(episodes), func(t *testing.T) {
			w := newSeasonShow(t, episodes, episodes)
			w.holds()
			got, err := w.bindAll(episodes)
			if err != nil || count(got, keep.FilledBound) != episodes-1 || got[2] != keep.FilledSkipped {
				t.Fatal(got, err)
			}
			if w.asked["one"] != 1 || w.lists != 0 {
				t.Errorf("%d requests, %d lists", w.asked["one"], w.lists)
			}
			for ep := 1; ep <= episodes; ep++ {
				if b := must(w.Store.Bindings(t.Context(), w.of(ep).ID))[0]; b.FilePath != epFile(ep) || b.HoldID == 0 {
					t.Fatalf("episode %d: %+v", ep, b)
				}
			}
			if n := w.ready(); n != episodes {
				t.Errorf("%d ready", n)
			}
		})
	}
}

// What an episode is told when it does not get a file, and why the others do.
func TestBindEpisodesEach(t *testing.T) {
	unread := func(err error) func(*seasonShow) {
		return func(w *seasonShow) {
			w.account = w.has("one", func(context.Context) ([]debrid.KeepFile, error) { return nil, err })
		}
	}
	for _, tc := range []struct {
		name  string
		setup func(w *seasonShow)
		want  map[int]keep.Filled // the rest is bound
		all   keep.Filled         // or nothing is, for this reason
	}{
		{name: "all"},
		{name: "one is not in it", setup: func(w *seasonShow) { w.files = slices.Delete(w.files, 3, 4) }, want: map[int]keep.Filled{4: keep.FilledAbsent}},
		{name: "one not selected", setup: func(w *seasonShow) { w.files[3].Selected = false }, want: map[int]keep.Filled{4: keep.FilledAbsent}},
		{name: "another show's in its place", setup: func(w *seasonShow) { w.files[3] = file("Harbour.Lights.S01E04.mkv") }, want: map[int]keep.Filled{4: keep.FilledAbsent}},
		{name: "two shows in it", setup: func(w *seasonShow) {
			for ep := 1; ep <= 6; ep++ {
				w.files = append(w.files, file(fmt.Sprintf("Harbour.Lights.S01E%02d.mkv", ep+6)))
			}
		}},
		{name: "a name that says the number alone", setup: func(w *seasonShow) { w.files[3] = file("04. Fourth.mkv") }, want: map[int]keep.Filled{}},
		{name: "blocked for one while the files are read", setup: func(w *seasonShow) {
			w.Bars = func(key core.RatingKey, _ core.Release) bool { return key == core.EpisodeKey(2, 1, 4) }
		}, want: map[int]keep.Filled{4: keep.FilledSkipped}},
		{name: "refused for one by its rules", setup: func(w *seasonShow) {
			rank := w.RankHeld
			w.RankHeld = func(ctx context.Context, title *core.Title, profile string, held []core.Release) ([]core.Release, error) {
				if title.Episode == 4 {
					return nil, nil
				}
				return rank(ctx, title, profile, held)
			}
		}, want: map[int]keep.Filled{4: keep.FilledSkipped}},
		{name: "a fact not stored for one", setup: func(w *seasonShow) {
			rank := w.RankHeld
			w.RankHeld = func(ctx context.Context, title *core.Title, profile string, held []core.Release) ([]core.Release, error) {
				if title.Episode == 4 {
					return nil, core.ErrSourceUnavailable
				}
				return rank(ctx, title, profile, held)
			}
		}, want: map[int]keep.Filled{4: keep.FilledUnclear}},
		{name: "one has a job", setup: func(w *seasonShow) { w.give(4, rankedHash(3)) }, want: map[int]keep.Filled{4: keep.FilledSkipped}},
		{name: "one is picked while the files are read", setup: func(w *seasonShow) {
			w.account = w.has("one", func(ctx context.Context) ([]debrid.KeepFile, error) {
				must(w.Store.AddJob(ctx, keep.Job{KeepID: w.of(4).ID, Kind: keep.JobRetry, Reason: keep.ReasonPicked, ResumeRelease: pickOf(packFor(4, rankedHash(3))).encode()}))
				return w.files, nil
			})
		}, want: map[int]keep.Filled{4: keep.FilledSkipped}},
		{name: "the account does not answer", setup: unread(core.ErrWaitingForSlot), all: keep.FilledUnclear},
		{name: "gone from the account", setup: unread(debrid.ErrGone), all: keep.FilledUnclear},
		{name: "being removed", setup: func(w *seasonShow) {
			w.RemovalStarted = func(context.Context, string, string, string) (bool, error) { return true, nil }
		}, all: keep.FilledUnclear},
		{name: "its files not known yet", setup: unread(debrid.ErrFilesIncomplete), all: keep.FilledUnclear},
		{name: "dead", setup: func(w *seasonShow) {
			check(w.T, w.Vault.MarkHealth(w.Context(), vault.TorrentKey(fixtureHash), vault.HealthDead))
		}, all: keep.FilledUseless},
		{name: "one episode by its name", setup: func(w *seasonShow) {
			must(dbOf(w.Store).ExecContext(w.Context(), `UPDATE keep_holds SET name='Signal.S01E02.1080p'`))
		}, all: keep.FilledUseless},
		{name: "picked by hand for its one title", setup: func(w *seasonShow) {
			must(dbOf(w.Store).ExecContext(w.Context(), `UPDATE keep_bindings SET bound_by='pick' WHERE hold_id IS NOT NULL`))
		}, all: keep.FilledSkipped},
		{name: "not held any more", setup: func(w *seasonShow) {
			must(dbOf(w.Store).ExecContext(w.Context(), `UPDATE keep_routes SET status='gone'`))
		}, all: keep.FilledUnclear},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newSeasonShow(t, 6, 6)
			w.holds()
			if tc.setup != nil {
				tc.setup(w)
			}
			got, err := w.bindAll(6)
			if err != nil {
				t.Fatal(err)
			}
			for ep := 1; ep <= 6; ep++ {
				want := keep.FilledBound
				if f, ok := tc.want[ep]; ok {
					want = f
				}
				if tc.all != "" {
					want = tc.all
				}
				if ep == 2 {
					want = keep.FilledSkipped // it holds it
				}
				if got[ep] != want {
					t.Errorf("episode %d: %q, want %q", ep, got[ep], want)
				}
				if bound := must(w.Store.Bindings(t.Context(), w.of(ep).ID))[0].HoldID != 0; bound != (want == keep.FilledBound || ep == 2) {
					t.Errorf("episode %d: bound %t", ep, bound)
				}
			}
			if n := w.asked["one"]; n > 1 {
				t.Errorf("%d requests", n)
			}
		})
	}
}

// An episode the first account's item lacks is taken from the second's.
func TestBindEpisodesOnTwoAccounts(t *testing.T) {
	w := newSeasonShow(t, 6, 6)
	second := w.has("two", func(context.Context) ([]debrid.KeepFile, error) { return w.files, nil })
	second.Items = w.account.Items
	w.more = []debrid.KeepInventory{second}
	w.holds()
	w.account = w.has("one", func(context.Context) ([]debrid.KeepFile, error) { return w.files[:4], nil })
	got, err := w.bindAll(6)
	if err != nil || count(got, keep.FilledBound) != 5 || w.asked["one"] != 1 || w.asked["two"] != 1 {
		t.Fatal(got, err, w.asked)
	}
	if n := w.ready(); n != 6 {
		t.Errorf("%d ready", n)
	}
}

// What one account's item lacks is not absent while nobody knows the files of
// another's, and the providers of one account are the same item.
func TestBindEpisodesPartly(t *testing.T) {
	w := newSeasonShow(t, 6, 6)
	second := w.has("two", func(context.Context) ([]debrid.KeepFile, error) { return w.files, nil })
	second.Items = w.account.Items
	w.more = []debrid.KeepInventory{second}
	w.holds()
	w.account = w.has("one", func(context.Context) ([]debrid.KeepFile, error) { return w.files[:4], nil })
	w.more[0].Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
		return nil, debrid.ErrFilesIncomplete
	}
	got, err := w.bindAll(6)
	if err != nil || count(got, keep.FilledBound) != 3 || got[5] != keep.FilledUnclear || got[6] != keep.FilledUnclear {
		t.Fatal(got, err)
	}

	// An item on an account whose user nobody knows at the moment.
	w = newSeasonShow(t, 6, 6)
	second = w.has("two", func(context.Context) ([]debrid.KeepFile, error) { return w.files, nil })
	second.Fingerprint, second.Items = "another user", w.account.Items
	w.more = []debrid.KeepInventory{second}
	w.holds()
	w.account = w.has("one", func(context.Context) ([]debrid.KeepFile, error) { return w.files[:4], nil })
	w.more[0].Fingerprint, w.more[0].CredentialFP = "", "new cred"
	if got, err := w.bindAll(6); err != nil || count(got, keep.FilledBound) != 3 || got[5] != keep.FilledUnclear || got[6] != keep.FilledUnclear {
		t.Fatal("an account not identified:", got, err)
	}

	w = newSeasonShow(t, 6, 6)
	w.holds()
	alias := w.account
	alias.ProviderID = "alias"
	w.more, w.account = []debrid.KeepInventory{w.account}, alias
	if got, err := w.bindAll(6); err != nil || count(got, keep.FilledBound) != 5 {
		t.Fatal("under an alias:", got, err)
	}
}

func TestBindEpisodesTooMany(t *testing.T) {
	w := newSeasonShow(t, keep.BindMost+1, 2)
	w.holds()
	if got, err := w.bindAll(keep.BindMost + 1); err == nil || count(got, keep.FilledBound) != 0 || len(w.asked) != 0 {
		t.Fatal(got, err)
	}
}

// A failed commit binds nothing and says so; the next call binds all.
func TestBindEpisodesCut(t *testing.T) {
	w := newSeasonShow(t, 6, 6)
	w.holds()
	cut := errors.New("cut")
	remove := w.Store.OnEvidenceTx(func(context.Context, *sql.Tx, []string) error { return cut })
	got, err := w.bindAll(6)
	remove()
	if !errors.Is(err, cut) || count(got, keep.FilledUnclear) != 5 {
		t.Fatal(got, err)
	}
	if n := w.ready(); n != 1 {
		t.Fatalf("%d ready", n)
	}
	if got, err = w.bindAll(6); err != nil || count(got, keep.FilledBound) != 5 {
		t.Fatal(got, err)
	}
}
