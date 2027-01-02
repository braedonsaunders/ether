package resolver

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A saved choice of a local file counts only while the viewer may open it.
func TestSavedLocalVersionFollowsLibraryAccess(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	closedFiles := func(_ context.Context, u *core.User, guids []string) map[string]bool {
		closed := map[string]bool{}
		for _, guid := range guids {
			closed[guid] = !slices.Contains(u.AllowedLibraries, 40)
		}
		return closed
	}
	svc := New(&fakeIndexer{releases: testViewerChoiceReleases()}, fakeHealth{}, db, testCfg(), Options{ClosedFiles: closedFiles})
	defer svc.Close()

	title := matrixTitle()
	own := testViewerChoiceReleases()[1]
	own.ID, own.GUID, own.Protocol, own.Indexer, own.IndexerID = "local:own", "local-file:7", "direct", "Local", ""
	if err := svc.RecordViewerChoice(ctx, 1, title, "slot:alt1", own, nil); err != nil {
		t.Fatal(err)
	}

	for _, step := range []struct {
		who       string
		libraries []core.LibraryID
		want      bool
	}{
		{"with the library", []core.LibraryID{1, 40}, true},
		{"without the library", []core.LibraryID{1}, false},
		{"with access again", []core.LibraryID{1, 40}, true},
		{"with every library", nil, true},
	} {
		viewer := &core.User{ID: 1, AllowedLibraries: step.libraries}
		summary, err := svc.ViewerChoiceSummary(ctx, viewer, title)
		if err != nil {
			t.Fatal(err)
		}
		if got := summary != nil; got != step.want {
			t.Errorf("%s: the saved choice is shown = %t, want %t", step.who, got, step.want)
		}
		slots, err := svc.VersionSlots(ctx, core.ResolveRequest{Title: title, User: viewer, Client: appleTVCaps()}, core.MaxVariants, true)
		if err != nil {
			t.Fatal(err)
		}
		offered := slices.ContainsFunc(slots, func(v core.ReleaseVariant) bool { return v.Release.ID == own.ID })
		if offered != step.want {
			t.Errorf("%s: the saved file is offered = %t, want %t", step.who, offered, step.want)
		}
	}
}
