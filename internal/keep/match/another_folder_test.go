package match

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Of a torrent with two shows that only their folders tell apart, no way to a copy
// takes the other show's file for the episode. A release that a person picked for the
// title is theirs to judge, and gives what it has.
func TestAnotherShowsFolder(t *testing.T) {
	hash := rankedHash(3)
	// Exercise the choice handed to the provider before it selects files,
	// then return the requested outcome to test binding independently.
	single := func(picked bool, outcome debrid.KeepOutcome) func(*seasonShow, bool) keep.Job {
		return func(w *seasonShow, take bool) keep.Job {
			id := fixtureHash
			if outcome == "" {
				w.answers("", core.ErrSourceUnavailable)
			} else {
				id, w.account.Items = hash, nil
				add := w.answersAs(outcome)
				w.Add = func(ctx context.Context, provider string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
					list, _ := fileList(w.files)
					if (q.OtherShow == nil) != picked {
						w.Error("wrong folder check at add")
					}
					if _, err := debrid.KeepChoose(list, q.Release, q.Title, q.OtherShow); (err == nil) != take {
						w.Errorf("choice before selection: %v", err)
					}
					return add(ctx, provider, q)
				}
			}
			r := packFor(4, id)
			w.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return []core.Release{r}, nil }
			j := w.job(4)
			if picked {
				j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(r).encode()
				j = must(w.Store.UpdateJob(w.Context(), j))
			}
			j = w.run(w.NewPass(), j)
			if outcome == debrid.KeepPending {
				j = w.run(w.NewPass(), w.arrives(j, hash))
			}
			return j
		}
	}
	for _, way := range []struct {
		name  string
		run   func(*seasonShow, bool) keep.Job
		pick  bool
		shows string
	}{
		{name: "stored list and NZB"},
		{name: "a pack that another episode has", run: func(w *seasonShow, take bool) keep.Job {
			w.holds()
			w.Search = func(_ context.Context, title *core.Title, _ string) ([]core.Release, error) {
				w.searched = append(w.searched, title.Episode)
				return nil, nil
			}
			j := w.run(w.NewPass(), w.job(4))
			if take && len(w.searched) != 0 || !take && !slices.Equal(w.searched, []int{4}) {
				w.Errorf("searched for %v", w.searched)
			}
			return j
		}},
		{name: "already there", run: single(false, ""), shows: "needs-you/nothing-added"},
		{name: "downloaded", run: single(false, debrid.KeepPending)},
		{name: "ready at once", run: single(false, debrid.KeepReady)},
		{name: "a season's job", shows: "not-held/no-release", run: func(w *seasonShow, _ bool) keep.Job {
			return w.run(w.NewPass(), w.give(4, fixtureHash))
		}},
		{name: "the rest of a season", run: func(w *seasonShow, take bool) keep.Job {
			w.holds()
			if got := must(w.bindAll(4))[4]; (got == keep.FilledBound) != take || !take && got != keep.FilledAbsent {
				w.Errorf("said %q", got)
			}
			return keep.Job{KeepID: w.of(4).ID}
		}},
		{name: "picked, already there", pick: true, run: single(true, "")},
		{name: "picked, downloaded", pick: true, run: single(true, debrid.KeepPending)},
	} {
		for _, tc := range []struct {
			beside, folder string
			refuse         bool
		}{
			{"Signal", "Harbour Lights", true},
			{"Signal", "Unknown Show", false},
			{"Signal", "Season 1", false},
			{"Signal", "Staffel 2", false},
			{"Signal/Season 1", "Harbour Lights/Season 1", true},
			{"Signal", "01. Harbour Lights", true},
			{"Signal", "[Grp] Harbour Lights [01-12][1080p]", false},
			{"Signal", "Harbour Lights (2019)", true},
			{"Signal", "Das Zeichen", false},
			{"Signal/Das Zeichen", "Signal/Harbour Lights", false},
			{"Signal and Harbour Lights/Signal", "Signal and Harbour Lights/Harbour Lights", true},
			{"Das Zeichen", "1883 S01", true},
			{"Signal", "Extras S01", true},
			{"Season 1", "Extras S01", false},
			{"Signal", "Lookup Error", false},
			{"Unknown Show", "Harbour Lights", false},
			{"Signal", "Harbour Lights/Das Zeichen", false},
		} {
			t.Run(way.name+"/"+tc.beside+"/"+tc.folder, func(t *testing.T) {
				w := newSeasonShow(t, 4, 0)
				want := tc.folder + "/S01E04.mkv"
				w.files = []debrid.KeepFile{file(tc.beside + "/S01E02.mkv"), file(tc.beside + "/S01E03.mkv"), file(want)}
				asked := map[string]bool{}
				w.OtherShow = func(_ context.Context, show core.RatingKey, name string) (bool, error) {
					if way.run == nil && asked[name] || show != core.ShowKey(2) || way.pick || name == "Das Zeichen" {
						t.Errorf("unexpected lookup for %d, %q", show, name)
					}
					asked[name] = true
					switch name {
					case "Harbour Lights", "1883", "Extras":
						return true, nil
					case "Lookup Error":
						return true, core.ErrSourceUnavailable
					}
					return false, nil
				}
				w.Title = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
					title := epTitle(key)
					title.ShowTitle, title.ShowAlternativeTitles = "Signal", []string{"Das Zeichen"}
					title.SeasonTitle = "Season 1"
					return title, nil
				}
				if way.run == nil {
					ctx := t.Context()
					title := must(w.Title(ctx, core.EpisodeKey(2, 1, 4)))
					r := packFor(4, hash)
					var list []vault.TorrentFile
					var l vault.Layout
					for _, f := range w.files {
						list = append(list, vault.TorrentFile{Path: f.Path, Size: f.Size})
						l.Members = append(l.Members, vault.Member{Name: f.Path, Size: f.Size})
					}
					must(w.Vault.Put(ctx, vault.PutRequest{Release: r, Torrent: &vault.Torrent{InfoHash: hash, Files: list}}))
					has, known, err := PackEpisodes(w.Vault, w.OtherShow)(ctx, []core.Release{r, r}, []*core.Title{title, title})
					if err != nil || !known || !slices.Equal(has, []bool{!tc.refuse, !tc.refuse}) {
						t.Errorf("stored list: %v %v %v", has, known, err)
					}
					clear(asked)
					if m, ok := chooseNZB(title, r, &l, w.OtherShow.folders(ctx)); ok == tc.refuse || ok && m.Name != want {
						t.Errorf("NZB: %q %v", m.Name, ok)
					}
					return
				}
				take := !tc.refuse || way.pick
				j := way.run(w, take)
				if !way.pick && tc.folder == "Lookup Error" && !asked[tc.folder] {
					t.Error("lookup failure was not exercised")
				}
				if b := w.binding(j); (b.HoldID != 0) != take || take && b.FilePath != want {
					t.Fatalf("binding %+v, job %+v", b, j)
				}
				if take || way.shows == "" {
					return
				}
				for _, k := range must(w.Store.Page(t.Context(), 0, 1000, keep.Evidence{Configured: map[string]string{}})).Keeps {
					for _, r := range k.Rows {
						if r.TitleKey == j.TitleKey && (fmt.Sprint(r.State) != way.shows || len(j.Attempts) != 1 || j.Attempts[0].Outcome != keep.WrongFile || j.Adds != 0) {
							t.Errorf("shows %s, job %+v", r.State, j)
						}
					}
				}
			})
		}
	}
}
