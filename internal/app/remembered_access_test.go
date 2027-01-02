package app

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
)

// The app gives playback the library check that opening a file applies.
func TestRememberedCopyNeedsTheFolderLibrary(t *testing.T) {
	a, owner, libA, libB := setupSplitEpisodeFolders(t)
	ctx := context.Background()
	key := core.EpisodeKey(1396, 1, 2) // only Folder B has it
	files, err := a.localMediaService().LocalReleases(ctx, localmedia.TitleIdentity{TMDB: 1396}, 1, 2)
	if err != nil || len(files) != 1 {
		t.Fatalf("local files = %+v, %v", files, err)
	}
	with := &core.User{ID: owner.ID, AllowedLibraries: []core.LibraryID{libA.ID, libB.ID}}
	without := &core.User{ID: owner.ID, AllowedLibraries: []core.LibraryID{libA.ID}}
	payload := (adapters.LocalPayload{LocalRef: files[0].GUID, ReleaseID: files[0].ID}).Encode()
	if err := a.playback.Remember(ctx, with, key, core.ClientCaps{}, &core.Resolution{Title: key, Release: files[0], NZB: payload}); err != nil {
		t.Fatal(err)
	}

	for _, step := range []struct {
		who    string
		viewer *core.User
		want   bool
	}{
		{"with the library", with, true},
		{"without the library", without, false},
		{"with access again", with, true},
	} {
		point, err := a.playback.ResumeFor(ctx, step.viewer, key, core.ClientCaps{})
		if err != nil {
			t.Fatal(err)
		}
		if got := point != nil; got != step.want {
			t.Errorf("%s: the remembered file is used = %t, want %t", step.who, got, step.want)
		}
	}
}
