package plex

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type testReleaseChoices struct {
	testEditions
	choice core.ReleaseVariant
}

func (v testReleaseChoices) VersionSlots(context.Context, core.ResolveRequest, int, bool) ([]core.ReleaseVariant, error) {
	return []core.ReleaseVariant{{ID: "slot:auto", Label: "Auto", Auto: true, Info: sampleInfo}}, nil
}

func (v testReleaseChoices) ReleaseChoices(context.Context, core.ResolveRequest, bool) ([]core.ReleaseVariant, error) {
	return []core.ReleaseVariant{v.choice}, nil
}

func (v testReleaseChoices) CheckReleaseChoice(context.Context, core.ResolveRequest, core.Release, core.MediaInfo) error {
	return nil
}

func (v testReleaseChoices) LookupReleaseChoice(context.Context, core.RatingKey, string) (core.Release, bool) {
	return v.choice.Release, true
}

type testReleaseChoicePolicy struct {
	frontend.ViewerPolicy
	testListingDefaults
	block int64
}

func (p testReleaseChoicePolicy) Allowed(*core.User, *core.Title) bool { return true }
func (p testReleaseChoicePolicy) CanChooseRelease(u *core.User) bool {
	return u != nil && u.ID != p.block
}
func (p testReleaseChoicePolicy) DiscoveryAllowed(*core.User, *core.Title) bool { return true }

func TestReleaseChoiceEndpointAndPlayback(t *testing.T) {
	f, pb := newVariantPlaybackFixture(t)
	const release = "release-for-choice"
	f.srv.setVariants(testReleaseChoices{testEditions: testEditions{src: f.resolver}, choice: core.ReleaseVariant{
		ID: release, Label: "1080p WEB-DL", Info: sampleInfo, Availability: core.VersionCached,
		Release: core.Release{ID: release, Name: "Fight.Club.1999.1080p.WEB-DL", Size: 4 << 30, Info: core.ReleaseInfo{Height: 1080, Source: core.SourceWEBDL}},
	}})
	f.srv.setTestPolicy(testReleaseChoicePolicy{})
	detail := "/library/metadata/" + fightClub.Key.String()
	if w := f.get(t, detail); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Ready") ||
		strings.Contains(w.Body.String(), "Ready to play") || strings.Contains(w.Body.String(), "Needs download") ||
		strings.Count(w.Body.String(), "<Media ") != 2 {
		t.Fatalf("stock Play Version menu: %d %s", w.Code, w.Body)
	}
	path := detail + "/ether/releases"
	w := f.get(t, path)
	var body struct {
		Releases          []listedReleaseChoice
		LiveSearchAllowed bool
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusOK || len(body.Releases) != 1 || !body.LiveSearchAllowed {
		t.Fatalf("first listing: status=%d body=%s err=%v", w.Code, w.Body, err)
	}
	row := body.Releases[0]
	// #1557: the release row reports the probed payload size.
	if !row.Cached || row.PartKey == "" || row.Size != 8_000_000_000 {
		t.Fatalf("candidate metadata: %+v", row)
	}
	w = f.get(t, path)
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusOK || body.LiveSearchAllowed {
		t.Fatalf("listing during cooldown: status=%d body=%s err=%v", w.Code, w.Body, err)
	}
	if w := f.get(t, row.PartKey, "X-Plex-Token", friendToken); w.Code != http.StatusNotFound {
		t.Fatalf("another viewer's Part: %d %s", w.Code, w.Body)
	}
	if w := f.get(t, row.PartKey); w.Code != http.StatusOK {
		t.Fatalf("chosen Part: %d %s", w.Code, w.Body)
	}
	if w := f.get(t, row.PartKey, "Range", "bytes=0-1"); w.Code != http.StatusPartialContent && w.Code != http.StatusOK {
		t.Fatalf("continuing the admitted Part: %d %s", w.Code, w.Body)
	}
	pb.mu.Lock()
	played := append([]string(nil), pb.variantCalls...)
	pb.mu.Unlock()
	if len(played) != 1 || played[0] != release {
		t.Fatalf("played %v, want %q", played, release)
	}
	f.srv.setTestPolicy(testReleaseChoicePolicy{block: ownerUser.ID})
	if w := f.get(t, detail); w.Code != http.StatusOK || strings.Contains(w.Body.String(), " · Ready") ||
		strings.Contains(w.Body.String(), "Ready to play") || strings.Count(w.Body.String(), "<Media ") != 1 {
		t.Fatalf("revoked stock release choices: %d %s", w.Code, w.Body)
	}
	for _, target := range []string{path, row.PartKey} {
		if w := f.get(t, target); w.Code != http.StatusForbidden {
			t.Fatalf("revoked release choice for %s: %d %s", target, w.Code, w.Body)
		}
	}
}

func TestPlexReleaseChoiceMergeKeepsReadyCopyAndSeparateFiles(t *testing.T) {
	const slot = core.VersionSelectorPrefix + "eyJrIjoiYWx0ZXJuYXRpdmUifQ"
	first, second := 0, 1
	pack := core.Release{ID: "original", InfoHash: strings.Repeat("a", 40), Target: &core.ReleaseTarget{FileIndex: &first}}
	alt := core.ReleaseVariant{ID: slot, Release: pack, Availability: core.VersionFetch}
	cached := core.ReleaseVariant{Release: pack, Availability: core.VersionCached}
	cached.Release.ID = "cached-copy"
	otherFile := cached
	otherFile.Release.ID = "other-file"
	otherFile.Release.Target = &core.ReleaseTarget{FileIndex: &second}
	otherRelease := cached
	otherRelease.Release.ID, otherRelease.Release.InfoHash = "other-release", strings.Repeat("b", 40)
	versions := []core.ReleaseVariant{{Auto: true}, alt}

	out := mergePlexReleaseChoices(versions, []core.ReleaseVariant{cached, otherFile, otherRelease}, &Request{}, false)
	if len(out) != 4 || !out[0].Auto || out[1].ID != slot || out[1].Release.ID != cached.Release.ID ||
		out[1].Availability != core.VersionCached || out[2].Release.ID != otherFile.Release.ID ||
		out[3].Release.ID != otherRelease.Release.ID || versions[1].Release.ID != pack.ID {
		t.Fatalf("unexpected picker projection: %+v", out)
	}

	// A cached Usenet/vault choice that matches Auto's corroborated release
	// upgrades Auto in place instead of appending a duplicate non-Auto row.
	usenetName := "Star.Blazers.2199.S01E01.1080p.WEB-DL.AAC2.0.H.265-GRP.mkv"
	autoRel := core.Release{
		ID: "indexer-usenet-1080", Name: usenetName, Size: 322_122_547,
		Protocol: core.ProtocolUsenet, Info: core.ReleaseInfo{Height: 1080, Source: core.SourceWEBDL},
	}
	vaultChoice := core.ReleaseVariant{
		Label:        "1080p WEB-DL",
		Availability: core.VersionCached,
		Release: core.Release{
			ID: "vault-usenet-1080", Name: usenetName, Size: 322_122_547,
			Protocol: core.ProtocolUsenet, Info: core.ReleaseInfo{Height: 1080, Source: core.SourceWEBDL},
		},
	}
	fetch720 := core.ReleaseVariant{
		Label:        "720p WEB-DL",
		Availability: core.VersionFetch,
		Release: core.Release{
			ID: "indexer-usenet-720", Name: "Star.Blazers.2199.S01E01.720p.WEB-DL.AAC2.0.H.264-GRP.mkv", Size: 429_496_730,
			Protocol: core.ProtocolUsenet, Info: core.ReleaseInfo{Height: 720, Source: core.SourceWEBDL},
		},
	}
	merged := mergePlexReleaseChoices(
		[]core.ReleaseVariant{{ID: core.KindAutoVersionID, Auto: true, Release: autoRel, Availability: core.VersionFetch}},
		[]core.ReleaseVariant{vaultChoice, fetch720},
		&Request{Product: "Plex for Android (Mobile)"},
		true,
	)
	if len(merged) != 2 || !merged[0].Auto || merged[0].Availability != core.VersionCached ||
		strings.Contains(merged[1].Label, "Needs download") || strings.Contains(merged[1].Label, "Ready") {
		t.Fatalf("expected Auto upgraded in place and fetch choice without status text, got %+v", merged)
	}
}

func TestReleaseChoiceHandleAllowsOneAdmission(t *testing.T) {
	var store releaseChoices
	now := time.Unix(1, 0)
	item := core.MovieKey(9)
	parts, ok := store.issueHandles(1, item, []core.ReleaseVariant{{Release: core.Release{ID: "copy"}}}, now)
	if !ok || len(parts) != 1 || parts[0] == 0 {
		t.Fatal("no handle issued")
	}
	id := releaseHandleSelector(parts[0])
	if _, err := store.handle(id, 1, item, now, true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.handle(id, 1, item, now, true); !errors.Is(err, core.ErrPreparing) {
		t.Fatalf("concurrent handle open: %v", err)
	}
	store.finish(id, "", now)
	if _, err := store.handle(id, 1, item, now, true); err != nil {
		t.Fatalf("retry pending open: %v", err)
	}
	store.finish(id, "play-1", now)
	if _, err := store.handle(id, 1, item, now, true); !errors.Is(err, core.ErrVersionUnavailable) {
		t.Fatalf("replayed handle: %v", err)
	}
	if _, err := store.handle(id, 1, item, now.Add(playIdentityTTL), false); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("expired handle: %v", err)
	}
}
