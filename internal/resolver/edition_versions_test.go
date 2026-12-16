package resolver

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestEditionVersionsKeepOrdinarySlotsAndUseBestCopy(t *testing.T) {
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	defer svc.Close()
	req := core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}
	profile := core.QualityProfile{MaxHeight: 2160}
	copyOf := func(id, edition string, height int) core.Release {
		r := rel(id, "The.Signal.1999.1080p.BluRay.x264-GRP", 4000)
		r.Info.Edition, r.Info.Height = edition, height
		return r
	}
	extended := copyOf("extended-uhd", "Extended Edition", 2160)
	extendedHD := copyOf("extended-hd", "Extended Cut", 1080)
	theatrical := copyOf("theatrical-hd", "", 1080)
	taggedTheatrical := copyOf("tagged-theatrical", "Theatrical Cut", 1080)
	director := copyOf("director-hd", "DC", 1080)
	ordinary := make([]core.ReleaseVariant, core.MaxVariants)
	ordinary[0] = core.ReleaseVariant{ID: versionSlot{Kind: "auto"}.id(), Auto: true, Release: extended}
	for i := range ordinary[1:] {
		ordinary[i+1].ID = versionSlot{Kind: "alternative", Ordinal: i}.id()
	}
	ordinary[1].Release = extendedHD
	ordinary[2].Release = director
	wantOrdinary := slices.Clone(ordinary)

	strict := []candidate{{rel: extended}, {rel: extendedHD}, {rel: theatrical}, {rel: taggedTheatrical}, {rel: director}}
	got := svc.withEditionVersions(t.Context(), req, ordinary, strict, nil, profile, nil, true, core.MaxVariants)
	if len(got) != core.MaxVariants+2 {
		t.Fatalf("menu has %d rows, want %d", len(got), core.MaxVariants+2)
	}
	for i, row := range wantOrdinary {
		if got[i].ID != row.ID || got[i].Release.ID != row.Release.ID {
			t.Fatalf("ordinary row %d changed selection", i)
		}
	}
	if got[0].MenuEdition != "Extended" || got[1].MenuEdition != "Extended" || got[1].EditionSlot ||
		got[2].MenuEdition != "Director's Cut" || !got[2].EditionSlot {
		t.Fatalf("unexpected Auto, alternative, or Director's Cut edition labels")
	}
	for i, want := range []struct{ id, edition string }{
		{extended.ID, "Extended"},
		{theatrical.ID, "Theatrical"},
	} {
		row := got[core.MaxVariants+i]
		if row.ID != want.id || row.Release.ID != want.id || row.MenuEdition != want.edition || !row.EditionSlot {
			t.Errorf("edition row %d = %s (%s), want %s (%s)", i, row.ID, row.MenuEdition, want.id, want.edition)
		}
	}
	got[0].Release = theatrical
	labelEditionAuto(got)
	if got[0].MenuEdition != "" {
		t.Errorf("default Auto edition label = %q", got[0].MenuEdition)
	}

	for _, tc := range []struct {
		name   string
		ranked []candidate
		limit  int
	}{
		{"one edition with aliases", strict[:2], core.MaxVariants},
		{"one-row projection", strict, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			menu := svc.withEditionVersions(t.Context(), req, slices.Clone(wantOrdinary), tc.ranked, nil, profile, nil, true, tc.limit)
			if len(menu) != len(wantOrdinary) || slices.ContainsFunc(menu, func(v core.ReleaseVariant) bool { return v.MenuEdition != "" }) {
				t.Fatal("added edition choices where the menu should stay unchanged")
			}
		})
	}
}
