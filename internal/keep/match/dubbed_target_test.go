package match

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

const (
	dubbedFileName  = "The.Terminal.List.S01E02.L.Engramma.iTALiAN.1080p.AMZN.WEB-DL.DDP5.1.H.264-MeM.GP.mkv"
	siblingFileName = "The.Terminal.List.S01E02.Encoding.iTALiAN.1080p.WEB-DL.H.264-NTb.mkv"
)

// dubbedTitles is the sibling list the catalogue rebuilds for the show.
func dubbedTitles(context.Context, *core.Title) []string {
	return []string{"Encoding", "Consolidation"}
}

func dubbedTitle() *core.Title {
	return &core.Title{Key: core.EpisodeKey(2, 1, 2), Type: core.TypeEpisode, ShowKey: core.ShowKey(2), Season: 1, Episode: 2,
		Title: "The Engram", ShowTitle: "The Terminal List", ShowYear: 2022, Released: executionTime.AddDate(-1, 0, 0)}
}

// dubbedPickTarget is a stored dubbed target as the choice keeps it
// (TitleLanguages only) or as an older row stored it (with its full list).
func dubbedPickTarget(full bool) *core.ReleaseTarget {
	t := &core.ReleaseTarget{Season: 1, Episode: 2, ShowYear: 2022, EpisodeTitle: "The Engram", TitleLanguages: []string{"en"}}
	if full {
		t.OtherEpisodeTitles = []string{"Encoding", "Consolidation"}
	}
	return t
}

func dubbedPick(full bool) core.Release {
	return core.Release{ID: "dub", IndexerID: "idx", InfoHash: rankedHash(0), Protocol: core.ProtocolTorrent,
		Name: dubbedFileName, Size: 1 << 30, Target: dubbedPickTarget(full)}
}

// runDubbedPick runs a hand pick of stored, whose only available file is
// files, with siblings as the catalogue rebuild.
func runDubbedPick(t *testing.T, stored core.Release, siblings func(context.Context, *core.Title) []string, files ...string) (keep.Job, keep.Binding) {
	t.Helper()
	ctx := t.Context()
	s, j := execution(t)
	title := dubbedTitle()
	s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return title, nil }
	s.EpisodeTitles = siblings
	s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return []core.Release{stored}, nil }
	j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(stored).encode()
	j = must(s.Store.UpdateJob(ctx, j))
	heldItems(&s, stored.InfoHash)
	a := s.Inventories(ctx)[0]
	list := make([]debrid.KeepFile, 0, len(files))
	for _, name := range files {
		list = append(list, file(name))
	}
	a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) { return list, nil }
	s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
	j = finish(t, s, j, s.NewPass().Run(ctx, j))
	b, _ := s.Store.Bindings(ctx, j.KeepID)
	if len(b) == 0 {
		return j, keep.Binding{}
	}
	return j, b[0]
}

// A compact stored dubbed target rebuilds its sibling list from the catalogue:
// the kept dubbed file still opens after the round trip.
func TestDubbedPickRebuildsSiblingTitlesFromCatalogue(t *testing.T) {
	j, b := runDubbedPick(t, dubbedPick(false), dubbedTitles, dubbedFileName)
	if j.Status != keep.JobDone || b.FilePath != dubbedFileName {
		t.Fatalf("job %s %s, bound %q; want done and %q", j.Status, j.Outcome, b.FilePath, dubbedFileName)
	}
}

// The rebuilt list still refuses a file naming another episode of the series.
func TestDubbedPickRefusesAnotherEpisodesTitle(t *testing.T) {
	j, b := runDubbedPick(t, dubbedPick(false), dubbedTitles, siblingFileName)
	if j.Status == keep.JobDone || b.FilePath == siblingFileName {
		t.Fatalf("a file naming another episode was accepted: job %s %s, bound %q", j.Status, j.Outcome, b.FilePath)
	}
}

// When no complete list can be rebuilt, TitleLanguages is cleared as well and
// the strict check refuses the translated subtitle. Never an empty exclusion
// list with the marker left on.
func TestDubbedPickWithoutRebuildAppliesStrictCheck(t *testing.T) {
	for name, siblings := range map[string]func(context.Context, *core.Title) []string{
		"no catalogue source": nil,
		"no stored titles":    func(context.Context, *core.Title) []string { return nil },
	} {
		t.Run(name, func(t *testing.T) {
			j, b := runDubbedPick(t, dubbedPick(false), siblings, dubbedFileName)
			if j.Status == keep.JobDone || b.FilePath == dubbedFileName {
				t.Fatalf("accepted with no rebuilt list: job %s %s, bound %q", j.Status, j.Outcome, b.FilePath)
			}
		})
	}
	var p pass
	got := p.episodeTitles(context.Background(), dubbedTitle(), dubbedPickTarget(false))
	if got == nil || len(got.TitleLanguages) != 0 || len(got.OtherEpisodeTitles) != 0 {
		t.Fatalf("failed rebuild left %+v, want both fields cleared", got)
	}
}

// A target stored before this change, with its full list, still opens the
// dubbed file and refuses another episode's title without touching the
// catalogue.
func TestOldStoredDubbedTargetWithFullListStillWorks(t *testing.T) {
	j, b := runDubbedPick(t, dubbedPick(true), nil, dubbedFileName)
	if j.Status != keep.JobDone || b.FilePath != dubbedFileName {
		t.Fatalf("old target: job %s %s, bound %q", j.Status, j.Outcome, b.FilePath)
	}
	j, b = runDubbedPick(t, dubbedPick(true), nil, siblingFileName)
	if j.Status == keep.JobDone || b.FilePath == siblingFileName {
		t.Fatalf("old target accepted another episode's title: job %s %s, bound %q", j.Status, j.Outcome, b.FilePath)
	}
}

// giveDubbedSeason gives episode ep the season's job for rel.
func giveDubbedSeason(w *seasonShow, ep int, rel core.Release) keep.Job {
	w.Helper()
	p, ok := keep.ParsePick(pickOf(rel).encode())
	if !ok {
		w.Fatalf("pick of %+v is not usable", rel)
	}
	j := must(w.Store.AddJob(w.Context(), keep.Job{KeepID: w.of(ep).ID, Kind: keep.JobAdd}))
	must(dbOf(w.Store).ExecContext(w.Context(), `UPDATE keep_jobs SET kind=?,resume_release=? WHERE id=?`, keep.JobSeason, p.Encode(), j.ID))
	return must(w.Store.Job(w.Context(), j.ID))
}

// A season's stored dubbed pick rebuilds the same list: the dubbed pack file
// opens, and a file naming another episode is still refused.
func TestDubbedSeasonPickRebuildsAndRefusesAnotherEpisode(t *testing.T) {
	newPick := func() core.Release {
		r := pack
		r.Target = &core.ReleaseTarget{Season: 1, Episode: 2, PackID: "parent", ShowYear: 2022, EpisodeTitle: "The Engram", TitleLanguages: []string{"en"}}
		return r
	}
	for _, tc := range []struct {
		name  string
		file  string
		bound bool
	}{
		{"dubbed pack file", dubbedFileName, true},
		{"file naming another episode", siblingFileName, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newSeasonShow(t, 6, 6)
			w.files = []debrid.KeepFile{file(tc.file)}
			w.EpisodeTitles = dubbedTitles
			j := w.run(w.NewPass(), giveDubbedSeason(w, 2, newPick()))
			b := w.binding(j)
			if got := j.Status == keep.JobDone; got != tc.bound {
				t.Fatalf("done=%v, want %v; job %s %s, bound %q", got, tc.bound, j.Status, j.Outcome, b.FilePath)
			}
			if tc.bound && b.FilePath != tc.file {
				t.Fatalf("bound %q, want %q", b.FilePath, tc.file)
			}
			if !tc.bound && b.FilePath == tc.file {
				t.Fatalf("bound the other episode's file %q", b.FilePath)
			}
		})
	}
}
