package match

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// turning is a seasonShow whose season has its turns, with the search, the job
// and the binding as they are, and the sources, the ranking and the account
// scripted. It counts what each of them is asked.
type turning struct {
	*seasonShow
	seasons  *keep.Seasons
	searches int
	sent     []string
	// found is what a search finds for an episode, with the steps of its quality.
	found func(ep int) ([]core.Release, []int)
	// answer is what the account says of an add.
	answer func(hash string) (debrid.KeepOutcome, error)
}

func newTurning(t *testing.T, episodes, files int) *turning {
	w := &turning{seasonShow: newSeasonShow(t, episodes, files)}
	must(dbOf(w.Store).ExecContext(t.Context(), `CREATE TABLE IF NOT EXISTS resolver_pins(rating_key BIGINT PRIMARY KEY, release_id TEXT NOT NULL, release_json TEXT NOT NULL,
 pinned_at BIGINT NOT NULL, last_status TEXT NOT NULL DEFAULT '', fallback INTEGER NOT NULL DEFAULT 0)`))
	w.account.Items = nil
	w.found = func(ep int) ([]core.Release, []int) {
		r := packFor(ep, rankedHash(1))
		r.Info.FullSeason, r.Info.Seasons = true, []int{1}
		return []core.Release{r}, []int{1}
	}
	w.answer = func(string) (debrid.KeepOutcome, error) { return debrid.KeepReady, nil }
	w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		check(t, q.Authorize(ctx, debrid.KeepDispatch{ProviderID: id, CredentialFP: id + " cred", InfoHash: q.Release.InfoHash, Purpose: q.Purpose, ClaimID: "claim", CachedOnly: !q.Download}))
		w.sent = append(w.sent, q.Release.InfoHash)
		outcome, err := w.answer(q.Release.InfoHash)
		r := debrid.KeepReceipt{Sent: true, Outcome: outcome, ClaimID: "claim"}
		if outcome == debrid.KeepReady {
			r.ItemID, r.Origin, r.Proof = "item", "created", "strong"
			w.account.Items = map[string][]debrid.KeepItem{q.Release.InfoHash: {{ID: "item", State: debrid.ObservedFinished}}}
		}
		return r, err
	}
	service := keep.Service{Store: w.Store, Season: func(t *core.Title) (int, bool) { return t.Season, true }, CatalogTitle: func(ctx context.Context, key core.RatingKey) (*core.Title, error) {
		return epTitle(key), nil
	}, ReviewSeason: func(ctx context.Context, of []core.KeepSeasonEpisode) (out []core.KeepSeasonReview, _ error) {
		w.searches++
		core.NoteSourceAnswer(ctx, core.SourceAnswered, time.Time{})
		for _, e := range of {
			rows, steps := w.found(e.Title.Episode)
			for i := range rows {
				rows[i].ID = fmt.Sprint(rows[i].ID, "/", e.Title.Episode)
			}
			out = append(out, core.KeepSeasonReview{KeepReview: core.KeepReview{Eligible: rows, Steps: steps, Ranked: true}})
		}
		return out, nil
	}}
	w.seasons = &keep.Seasons{Store: w.Store, Search: service.SearchSeasonAuto, AddsOn: func() bool { return true },
		Bind: func(ctx context.Context, show int64, seen keep.SeasonSeen, content string, keeps []int64) (map[int64]keep.Filled, error) {
			return w.BindEpisodes(ctx, show, seen, content, keeps)
		},
		Searchable: func(context.Context, core.RatingKey) (bool, error) { return true, nil }}
	return w
}

// turns has everything done that can be without waiting: the seasons' work and
// their jobs. It returns how long the seasons wait then.
func (w *turning) turns() time.Duration {
	w.Helper()
	for range 500 {
		did, wait, err := w.seasons.Next(w.Context())
		check(w.T, err)
		if did {
			continue
		}
		jobs := must(w.Store.DueJobs(w.Context(), 10))
		if len(jobs) == 0 {
			return wait
		}
		for _, j := range jobs {
			w.run(w.NewPass(), j)
		}
	}
	w.Fatal("no end")
	return 0
}

func (w *turning) holding() (eps []int) {
	w.Helper()
	for i := range w.episodes {
		if must(w.Store.Bindings(w.Context(), w.of(i+1).ID))[0].HoldID != 0 {
			eps = append(eps, i+1)
		}
	}
	return eps
}

// A season without a copy and a good pack: one search, one add, and every
// episode has its file.
func TestSeasonTurnWholeSeason(t *testing.T) {
	w := newTurning(t, 24, 24)
	wait := w.turns()
	if got := w.holding(); len(got) != 24 || w.searches != 1 || !slices.Equal(w.sent, []string{rankedHash(1)}) || wait != 0 {
		t.Fatalf("holds %v after %d searches, sent %v, waits %s", got, w.searches, w.sent, wait)
	}
	// Its files are read for the job, and once for all the others.
	t.Logf("%d lists of the account, %d requests for the item", w.lists, w.asked["one"])
	if w.asked["one"] > 2 {
		t.Errorf("%d requests for the item", w.asked["one"])
	}
}

// A pack without the file of the episode whose job got it: another episode's job
// finds it on the account and sends nothing, the others follow, and the one gets
// its single.
func TestSeasonTurnPackLacksOne(t *testing.T) {
	w := newTurning(t, 6, 6)
	packed, single := rankedHash(1), rankedHash(2)
	files := map[string][]debrid.KeepFile{packed: w.files[1:], single: w.files[:1]}
	items := map[string][]debrid.KeepItem{}
	w.found = func(ep int) ([]core.Release, []int) {
		r := packFor(ep, packed)
		r.Info.FullSeason, r.Info.Seasons = true, []int{1}
		one := packFor(ep, single)
		one.ID, one.Name, one.Target = "single", "Signal.S01E01.1080p.WEB-DL.H264-GRP", &core.ReleaseTarget{Season: 1, Episode: ep}
		one.Info = core.ReleaseInfo{Seasons: []int{1}, Episodes: []int{1}}
		if ep == 1 {
			return []core.Release{r, one}, []int{1, 1}
		}
		return []core.Release{r}, []int{1}
	}
	w.Offered = func(_ context.Context, title *core.Title, _ string, rel core.Release) ([]core.Release, error) {
		rel.Target = &core.ReleaseTarget{Season: 1, Episode: title.Episode}
		if rel.TorrentInfoHash() == packed {
			rel.Target.PackID = "parent"
		}
		return []core.Release{rel}, nil
	}
	w.answer = func(hash string) (debrid.KeepOutcome, error) {
		items[hash] = []debrid.KeepItem{{ID: "item " + hash, State: debrid.ObservedFinished}}
		if hash == packed {
			return debrid.KeepFailed, core.ErrWrongContent // it chose no file for the first
		}
		return debrid.KeepPending, nil
	}
	w.account.Files = func(_ context.Context, hash, _ string) ([]debrid.KeepFile, error) {
		w.asked["one"]++
		return files[hash], nil
	}
	w.account.State = func(_ context.Context, hash, _ string) debrid.KeepLookup {
		return debrid.KeepLookup{Answer: debrid.KeepPresent, Hash: hash, State: debrid.ObservedFinished}
	}
	w.account.Refresh = func(context.Context) debrid.KeepInventory { w.lists++; a := w.account; a.Items = items; return a }
	w.account.Items = items
	w.turns()
	if got := w.holding(); !slices.Equal(got, []int{2, 3, 4, 5, 6}) || w.searches != 1 || !slices.Equal(w.sent, []string{packed, single}) {
		t.Errorf("holds %v after %d searches, sent %v", got, w.searches, w.sent)
	}
}
