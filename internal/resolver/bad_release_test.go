package resolver

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// After the owner marks a release bad, nothing remembered for the title
// still points at it: the owner pin and viewers' remembered choices are
// gone, the next resolve picks another release, and the release is on the
// blocklist with the owner's reason.
func TestBadReleaseForgetsRememberedPicks(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	svc := New(&fakeIndexer{releases: movieReleases()}, fakeHealth{}, db, testCfg(), Options{})
	defer svc.Close()
	viewer := &core.User{ID: 7, Username: "carol"}
	preferRelease(t, svc, "hd", false)
	hd, ok := svc.LookupRelease("hd")
	if !ok {
		t.Fatal("release hd not cached")
	}
	if err := svc.RecordViewerChoice(ctx, viewer.ID, matrixTitle(), "", hd, nil); err != nil {
		t.Fatal(err)
	}
	if vc, ok := svc.ViewerChoiceFor(viewer.ID, matrixTitle().Key); !ok || vc.Release.ID != "hd" {
		t.Fatalf("setup: viewer choice %+v %t", vc, ok)
	}

	e, err := svc.Block(ctx, BlockRequest{ReleaseID: "hd", TitleKey: matrixTitle().Key, TitleName: "The Signal (1999)"}, "Fake · Blocked from Activity")
	if err != nil {
		t.Fatal(err)
	}
	if !e.Manual || e.Source != BlockOwner || e.Reason != "Fake · Blocked from Activity" || e.TitleKey != matrixTitle().Key {
		t.Fatalf("blocklist entry %+v", e)
	}
	if err := svc.ForgetReleasePicks(ctx, "hd", matrixTitle()); err != nil {
		t.Fatal(err)
	}

	if pin, ok := svc.PinFor(matrixTitle().Key); ok && pin.Release.ID == "hd" {
		t.Fatalf("owner pin still points at the blocked release: %+v", pin)
	}
	if vc, ok := svc.ViewerChoiceFor(viewer.ID, matrixTitle().Key); ok && vc.Release.ID == "hd" {
		t.Fatalf("viewer choice still points at the blocked release: %+v", vc)
	}
	// A restart reads the same: the choice is gone from the database too.
	svc2 := New(&fakeIndexer{releases: movieReleases()}, fakeHealth{}, db, testCfg(), Options{})
	defer svc2.Close()
	if vc, ok := svc2.ViewerChoiceFor(viewer.ID, matrixTitle().Key); ok && vc.Release.ID == "hd" {
		t.Fatalf("persisted viewer choice still points at the blocked release: %+v", vc)
	}
	res, err := svc.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), User: viewer})
	if err != nil {
		t.Fatal(err)
	}
	if res.Release.ID == "hd" {
		t.Fatal("the next play still picked the blocked release")
	}
}
