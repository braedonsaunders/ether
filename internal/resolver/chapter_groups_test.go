package resolver

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/store"
)

func parsedRelease(id, name string) core.Release {
	r := rel(id, name, 4000)
	r.Info = releaseparse.Parse(name)
	return r
}

func matchesChapters(r core.Release, f formatFacts) bool {
	return slices.Contains(builtinFormatMatches(r, core.QualityProfile{}, core.ClientCaps{}, f), core.FormatChapters)
}

func TestChaptersFormatMatchesStreamingWEBDL(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"The.Signal.1999.1080p.AMZN.WEB-DL.DDP5.1.H.264-GRP", true},
		{"Show.S01E02.2160p.NF.WEB-DL.DDP5.1.Atmos.DV.HDR.H.265-GRP", true},
		{"Show.S01E02.Pilot.DSNP.WEB-DL.1080p.DDP5.1.H.264-GRP", true},
		// A WEBRip is re-encoded from the stream: no promise of chapters.
		{"The.Signal.1999.1080p.AMZN.WEBRip.DDP5.1.x264-GRP", false},
		// No service tag.
		{"The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP", false},
		// A service tag in the title is a word, not a tag.
		{"Mad.Max.1979.1080p.WEB-DL.DD5.1.H.264-GRP", false},
		// A group named like a service is not a service.
		{"The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-NF", false},
		{"The.Signal.1999.1080p.BluRay.x264-GRP", false},
	} {
		r := parsedRelease("r", tc.name)
		if got := matchesChapters(r, formatFacts{}); got != tc.want {
			t.Errorf("%s: Likely has chapters = %v, want %v (source %q)", tc.name, got, tc.want, r.Info.Source)
		}
	}
	// A learned group matches whatever the source.
	if !matchesChapters(parsedRelease("r", "The.Signal.1999.1080p.BluRay.x264-GRP"), formatFacts{chapterGroup: true}) {
		t.Fatal("a group that ships chapters did not match")
	}
}

func TestChapterGroupThreshold(t *testing.T) {
	s := New(&fakeIndexer{}, nil, nil, testCfg(), Options{})
	defer s.Close()
	probe := func(name string, has bool) { s.RecordChapterProbe(parsedRelease(name, name), has) }

	probe("A.2020.1080p.BluRay.x264-Chap", true)
	probe("B.2020.1080p.BluRay.x264-CHAP", true)
	if s.groupShipsChapters("chap") {
		t.Fatal("2 files are not enough")
	}
	// The same file probed again counts once.
	probe("b.2020.1080p.bluray.x264-chap", true)
	if s.groupShipsChapters("Chap") {
		t.Fatal("a repeat probe of one file counted twice")
	}
	probe("C.2020.1080p.BluRay.x264-Chap", true)
	if !s.groupShipsChapters("CHAP") || !s.groupShipsChapters(" chap ") {
		t.Fatal("3 of 3 files with chapters should count, case-insensitively")
	}
	// 3 of 5 (60%) is below 70%.
	probe("D.2020.1080p.BluRay.x264-Chap", false)
	probe("E.2020.1080p.BluRay.x264-Chap", false)
	if s.groupShipsChapters("Chap") {
		t.Fatal("3 of 5 files should not count")
	}
	// 7 of 10 (70%) counts.
	for _, n := range []string{"F", "G", "H", "I"} {
		probe(n+".2020.1080p.BluRay.x264-Chap", true)
	}
	probe("J.2020.1080p.BluRay.x264-Chap", false)
	if !s.groupShipsChapters("Chap") {
		t.Fatal("7 of 10 files should count")
	}
	// A newer probe of a file replaces its verdict: 6 of 10.
	probe("F.2020.1080p.BluRay.x264-Chap", false)
	if s.groupShipsChapters("Chap") {
		t.Fatal("a file's newer verdict was not applied")
	}

	// Empty and placeholder groups are ignored.
	for i, name := range []string{"K.2020.1080p.BluRay.x264", "L.2020.1080p.BluRay.x264-NOGRP", "M.2020.1080p.BluRay.x264-NOGRP", "N.2020.1080p.BluRay.x264-NOGRP"} {
		r := parsedRelease(name, name)
		if i == 0 {
			r.Info.Group = ""
		}
		s.RecordChapterProbe(r, true)
	}
	if s.groupShipsChapters("") || s.groupShipsChapters("nogrp") {
		t.Fatal("an empty or placeholder group counted")
	}
	s.chapters.mu.Lock()
	_, kept := s.chapters.groups["nogrp"]
	s.chapters.mu.Unlock()
	if kept {
		t.Fatal("a placeholder group was remembered")
	}
}

func TestChapterGroupsPersistAndLoad(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	a := New(&fakeIndexer{}, nil, db, testCfg(), Options{})
	for _, n := range []string{"A", "B", "C"} {
		name := n + ".2020.1080p.BluRay.x264-Chap"
		a.RecordChapterProbe(parsedRelease(name, name), true)
	}
	a.RecordChapterProbe(parsedRelease("x", "X.2020.1080p.BluRay.x264-Bare"), false)
	if err := a.flushBookkeeping(ctx); err != nil {
		t.Fatal(err)
	}
	a.Close()

	b := New(&fakeIndexer{}, nil, db, testCfg(), Options{})
	defer b.Close()
	b.loadChapterFilesNow(ctx)
	if !b.groupShipsChapters("chap") {
		t.Fatal("a restarted resolver forgot the group")
	}
	if b.groupShipsChapters("bare") {
		t.Fatal("a group without chapters counted after restart")
	}
	// The background load at New and this one do not count files twice.
	b.chapters.mu.Lock()
	tally := b.chapters.groups["chap"]
	b.chapters.mu.Unlock()
	if tally != (chapterTally{with: 3}) {
		t.Fatalf("tally %+v, want 3 with chapters", tally)
	}
}

// Under the default 4K profile the hint adds its small score, and never
// lifts a release over a resolution step or a release type step.
func TestChaptersScoreIsATiebreakerUnderDefaultProfile(t *testing.T) {
	s := New(&fakeIndexer{}, nil, nil, testCfg(), Options{})
	defer s.Close()
	profile := config.DefaultQuality().Profiles[0]
	if profile.Name != "4K" || profile.CustomFormatScores[core.FormatChapters] != core.ChaptersScore {
		t.Fatalf("default profile %q scores chapters %d, want %d", profile.Name, profile.CustomFormatScores[core.FormatChapters], core.ChaptersScore)
	}
	title := matrixTitle()
	score := func(r core.Release) releaseScore {
		t.Helper()
		sc, err := s.scoreRelease(r, profile, core.ClientCaps{}, title, releasepolicy.Result{}, formatFacts{})
		if err != nil {
			t.Fatal(err)
		}
		return sc
	}
	amzn := parsedRelease("amzn", "The.Signal.1999.1080p.AMZN.WEB-DL.DDP5.1.H.264-GRP")
	plain := parsedRelease("plain", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP")
	uhd := parsedRelease("uhd", "The.Signal.1999.2160p.WEB-DL.DDP5.1.H.264-GRP")
	bluray := parsedRelease("bluray", "The.Signal.1999.1080p.BluRay.DDP5.1.x264-GRP")

	a, p := score(amzn), score(plain)
	if a.total-p.total != core.ChaptersScore {
		t.Fatalf("chapters adds %d, want %d", a.total-p.total, core.ChaptersScore)
	}
	if !slices.ContainsFunc(a.matches, func(m FormatMatch) bool {
		return m.ID == core.FormatChapters && m.Name == "Likely has chapters" && m.Score == core.ChaptersScore
	}) {
		t.Fatalf("matches %+v lack Likely has chapters", a.matches)
	}
	if b := score(bluray); b.total <= a.total {
		t.Fatalf("Blu-ray %d should outscore the AMZN WEB-DL %d", b.total, a.total)
	}

	rank := []RankingCandidate{
		{Index: 0, Release: amzn, LanguageOK: true, CustomFormatScore: a.total},
		{Index: 1, Release: uhd, LanguageOK: true, CustomFormatScore: score(uhd).total},
		{Index: 2, Release: plain, LanguageOK: true, CustomFormatScore: p.total},
	}
	SortRankingCandidates(rank, profile, title)
	if got := []int{rank[0].Index, rank[1].Index, rank[2].Index}; !slices.Equal(got, []int{1, 0, 2}) {
		t.Fatalf("order %v, want 2160p, then the AMZN 1080p, then the plain 1080p", got)
	}

	// A learned group earns the same hint on any release.
	for _, n := range []string{"A", "B", "C"} {
		name := n + ".2020.1080p.BluRay.x264-GRP"
		s.RecordChapterProbe(parsedRelease(name, name), true)
	}
	if got := score(plain).total - p.total; got != core.ChaptersScore {
		t.Fatalf("a learned group adds %d, want %d", got, core.ChaptersScore)
	}
}
