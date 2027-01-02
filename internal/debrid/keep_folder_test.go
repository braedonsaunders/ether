package debrid

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func harbourLights(_ core.RatingKey, title string) bool { return title == "Harbour Lights" }

// An explicit target also goes through the folder check. A hand pick
// and a choice without a title keep the original file.
func TestKeepChooseOtherShow(t *testing.T) {
	const theirs = "Harbour Lights/S01E04.mkv"
	files := []File{{Path: "Signal/S01E02.mkv", Size: 1 << 30}, {Path: theirs, Size: 1 << 30}}
	title := &core.Title{Type: core.TypeEpisode, Season: 1, Episode: 4}
	index := 1
	for name, target := range map[string]*core.ReleaseTarget{
		"none": nil, "number": {Season: 1, Episode: 4}, "file": {Season: 1, Episode: 4, ExactFile: theirs}, "place": {Season: 1, Episode: 4, FileIndex: &index},
	} {
		rel := core.Release{Name: "Signal.S01.1080p", Target: target}
		_, err := KeepChoose(files, rel, title, harbourLights)
		_, posted := KeepChooseNZB(files, rel, title, harbourLights)
		if !KeepOtherShow(err) || !KeepOtherShow(posted) || !KeepContentRefused(err) || !KeepFileMissing(err) || !errors.Is(err, core.ErrWrongContent) {
			t.Errorf("%s: %v, %v", name, err, posted)
		}
		if f, err := KeepChoose(files, rel, title, nil); err != nil || f.Path != theirs {
			t.Errorf("%s, picked: %q %v", name, f.Path, err)
		}
		if f, err := KeepChooseNZB(files, rel, title, nil); err != nil || f.Path != theirs {
			t.Errorf("%s, a picked NZB: %q %v", name, f.Path, err)
		}
	}
	// With a plain Extras folder the ordinary chooser needs an exact file.
	files[1].Path = "Extras/S01E04.mkv"
	rel := core.Release{Name: "Signal.S01", Target: &core.ReleaseTarget{Season: 1, Episode: 4, ExactFile: files[1].Path}}
	extras := func(_ core.RatingKey, name string) bool { return name == "Extras" }
	if _, err := KeepChoose(files, rel, title, extras); !KeepOtherShow(err) {
		t.Errorf("beside Signal: %v", err)
	}
	files[0].Path = "Season 1/S01E02.mkv"
	if _, err := KeepChoose(files, rel, title, extras); err != nil {
		t.Errorf("without proof: %v", err)
	}
}

// A waiting Real-Debrid item gets no selection for another show's file, unless a person
// picked its release.
func TestResumeSelectionOtherShow(t *testing.T) {
	for _, picked := range []bool{false, true} {
		var other OtherShow
		if !picked {
			other = harbourLights
		}
		db := store.OpenTest(t)
		a := newRDSelect(t, true, false, "/Show/S01E01.mkv", "/Harbour Lights/S01E02.mkv")
		s := keepAll(a.f.service(db, nil))
		fp := s.active()[0].accountFP()
		insertClaim(t, db, removingClaim{id: "claim", provider: "account", kind: "realdebrid", account: fp, hash: testHash, install: claimTestInstall, itemKind: itemTorrent, item: "77"})
		if _, err := db.ExecContext(t.Context(), `UPDATE debrid_claims SET lane='keep-add',proof='strong',origin='created' WHERE claim_id='claim'`); err != nil {
			t.Fatal(err)
		}
		rel := core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Show.S01", Target: &core.ReleaseTarget{Season: 1, Episode: 2}}
		err := s.ResumeKeepSelection(t.Context(), "account", KeepResume{ClaimID: "claim", CredentialFP: fp, ItemID: "77", Release: rel, OtherShow: other,
			Title: &core.Title{Type: core.TypeEpisode, Season: 1, Episode: 2}, AllowDownload: func() bool { return true },
			AuthorizeSelect: func(context.Context, KeepSelection) error { return nil }})
		if picked != (err == nil) || picked != (len(a.selects()) == 1) || !picked && !KeepContentRefused(err) {
			t.Errorf("picked %t: selected %v, %v", picked, a.selects(), err)
		}
	}
}
