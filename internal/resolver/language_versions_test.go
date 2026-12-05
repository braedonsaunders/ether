package resolver

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func langRel(id string, langs ...string) core.Release {
	return core.Release{ID: id, Info: core.ReleaseInfo{Height: 1080, Languages: langs}}
}

func TestReleaseCarriesLanguage(t *testing.T) {
	for _, tc := range []struct {
		name string
		rel  core.Release
		lang string
		want bool
	}{
		{"declared", langRel("a", "italian", "japanese"), "italian", true},
		{"declared by code", langRel("a", "italian"), "it", true},
		{"other", langRel("a", "french"), "italian", false},
		{"untagged is original", langRel("a"), "japanese", true},
		{"untagged is not a dub", langRel("a"), "italian", false},
		{"dual carries original", langRel("a", "dual"), "japanese", true},
		{"bare dual names no dub", langRel("a", "dual"), "italian", false},
		{"bare multi names no dub", langRel("a", "multi"), "italian", false},
		{"multi carries original", langRel("a", "multi"), "japanese", true},
	} {
		if got := releaseCarriesLanguage(tc.rel, tc.lang, "ja"); got != tc.want {
			t.Errorf("%s: carries(%v, %s) = %v, want %v", tc.name, tc.rel.Info.Languages, tc.lang, got, tc.want)
		}
	}
	dub := langRel("a", "dual")
	dub.SourceLanguage = "it"
	if !releaseCarriesLanguage(dub, "italian", "ja") {
		t.Error("indexer source language should name a bare DUAL dub")
	}
}

func TestLanguageVersionPicksBestPerLanguage(t *testing.T) {
	title := matrixTitle()
	title.Language = "ja"
	auto := langRel("auto", "japanese")
	ranked := []candidate{
		{rel: auto},
		{rel: langRel("ita-best", "italian", "japanese")},
		{rel: langRel("ita-worse", "italian")},
		{rel: langRel("eng-dual", "english", "japanese")},
		{rel: langRel("fre", "french")},
	}
	used := map[string]bool{"auto": true}
	picks := languageVersionPicks(ranked, auto, []string{"english", "italian", "japanese", "french"}, title, used)
	var ids []string
	for _, p := range picks {
		ids = append(ids, p.ID)
	}
	// Language order, best first per language, Auto's own language
	// skipped, and a release offered for one language is not repeated
	// for another.
	if want := []string{"eng-dual", "ita-best", "fre"}; !slices.Equal(ids, want) {
		t.Fatalf("picks = %v, want %v", ids, want)
	}
}

func TestLanguageVersionLanguagesSetting(t *testing.T) {
	cfg := testCfg()
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{})
	defer svc.Close()
	user := &core.User{AudioLanguages: []string{"en", "it", "fr", "de"}}
	if got := svc.languageVersionLanguages(core.QualityProfile{}, user); got != nil {
		t.Fatalf("off by default, got %v", got)
	}
	cfg.Resolver.LanguageVersions = true
	svc2 := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{})
	defer svc2.Close()
	got := svc2.languageVersionLanguages(core.QualityProfile{}, user)
	if want := []string{"english", "italian", "french"}; !slices.Equal(got, want) {
		t.Fatalf("languages = %v, want capped %v", got, want)
	}
}

// TestLanguageVersionsMenu is the lasting test for #1148: with the
// setting on, a Japanese title for a viewer who wants English and
// Italian lists Auto (unchanged) then the best English and Italian
// copies; version names show their audio languages in both menu paths.
func TestLanguageVersionsMenu(t *testing.T) {
	releases := []core.Release{
		rel("auto", "The.Signal.1999.2160p.UHD.BluRay.REMUX.HEVC.TrueHD.7.1.JPN-TOP", 60000),
		rel("ita", "The.Signal.1999.1080p.BluRay.x265.AAC.2.0.ITA.JPN-ITA", 12000),
		rel("eng", "The.Signal.1999.1080p.BluRay.x265.FLAC.2.0.ENG.JPN-ENG", 11000),
		rel("hd", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264.JPN-WEB", 8000),
	}
	title := matrixTitle()
	title.Language = "ja"
	user := &core.User{ID: 7, AudioLanguages: []string{"en", "it"}}
	run := func(t *testing.T, on bool) []core.ReleaseVariant {
		t.Helper()
		cfg := testCfg()
		cfg.Resolver.LanguageVersions = on
		svc := New(&fakeIndexer{releases: releases}, fakeHealth{}, nil, cfg, Options{})
		defer svc.Close()
		primeSearchCache(t, svc, appleTVCaps())
		req := core.ResolveRequest{Title: title, Client: appleTVCaps(), User: user}
		vs, err := svc.Variants(context.Background(), req, core.MaxVariants)
		if err != nil {
			t.Fatal(err)
		}
		if on {
			slots, err := svc.VersionSlots(context.Background(), req, core.MaxVariants, true)
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, v := range slots {
				if v.Release.ID != v.ID { // filled, not a placeholder
					ids = append(ids, v.Release.ID)
				}
			}
			if len(ids) < 3 || ids[1] != "eng" || ids[2] != "ita" {
				t.Fatalf("slot language versions after Auto = %v (slots %+v)", ids, slots)
			}
		}
		return vs
	}
	off := run(t, false)
	on := run(t, true)
	if len(off) == 0 || len(on) == 0 || off[0].Release.ID != on[0].Release.ID || !on[0].Auto {
		t.Fatalf("Auto changed: off %+v on %+v", off, on)
	}
	if len(on) < 3 || on[1].Release.ID != "eng" || on[2].Release.ID != "ita" {
		var ids []string
		for _, v := range on {
			ids = append(ids, v.Release.ID+":"+v.Label)
		}
		t.Fatalf("language versions after Auto = %v", ids)
	}
	for _, want := range []string{"ENG/JPN", "ITA/JPN"} {
		found := false
		for _, v := range on {
			if strings.Contains(v.Label, want) {
				found = true
			}
		}
		if !found {
			t.Errorf("no version label shows %s in %+v", want, on)
		}
	}
	// Names show languages with the setting off too.
	found := false
	for _, v := range off {
		if strings.Contains(v.Label, "JPN") {
			found = true
		}
	}
	if !found {
		t.Errorf("off menu labels show no language: %+v", off)
	}
	seen := map[string]bool{}
	for _, v := range on {
		if seen[v.Release.ID] {
			t.Errorf("duplicate release %s", v.Release.ID)
		}
		seen[v.Release.ID] = true
	}
}
