package mediabrowser

import (
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// A row without a copy knows only the most the profile allows. It is no "4K" copy, unless
// it is the row for that resolution.
func TestARowWithoutACopyNamesNoResolution(t *testing.T) {
	most := frontend.MediaInfo{Estimated: true, Streams: []frontend.StreamInfo{{Type: "video", Width: 3840, Height: 2160}}}
	row := func(slot core.VersionSlotSelector, label, release string) frontend.ReleaseVariant {
		id := slot.ID()
		v := frontend.ReleaseVariant{ID: id, Label: label, Auto: slot.Kind == "auto", Release: frontend.Release{ID: id}, Info: most}
		if release != "" {
			v.Release = frontend.Release{ID: release, Name: "The.Signal.1999.2160p.WEB-DL.H265-GRP", Info: frontend.ReleaseInfo{Height: 2160, Source: core.SourceWEBDL}}
		}
		return v
	}
	variants := []frontend.ReleaseVariant{
		row(core.VersionSlotSelector{Kind: "auto"}, "Auto", ""),
		row(core.VersionSlotSelector{Kind: "alternative"}, "Same-quality version 1", ""),
		row(core.VersionSlotSelector{Kind: "resolution", Height: 2160}, "4K UHD", ""),
		row(core.VersionSlotSelector{Kind: "alternative", Ordinal: 1}, "Same-quality version 2", "found"),
	}
	for _, app := range []frontend.Protocol{"jellyfin", "emby"} {
		t.Run(string(app), func(t *testing.T) {
			i := &instance{protocol: app, host: frontend.Host{VersionHandles: &issuedHandles{}}}
			r, viewer := httptest.NewRequest("GET", "/Users/1/Items/1", nil), &frontend.Viewer{ID: 1, IsOwner: true}
			key := frontend.MovieKey(1)
			var names []string
			for _, source := range i.releaseVersionSourcesWith(r, frontend.VersionScope{Viewer: viewer, Protocol: app}, key, frontend.Title{}, variants, i.defaultMediaSource(r, viewer, "tok", key), nil) {
				names = append(names, source.(map[string]any)["Name"].(string))
			}
			if want := []string{"Auto", "Same-quality version 1", "4K", "4K · WEB"}; !slices.Equal(names, want) {
				t.Fatalf("the menu reads %q, want %q", names, want)
			}
			// The page of a film names its rows from the stored menu.
			used := map[string]bool{}
			for n, v := range variants {
				stored := frontend.Version{ID: v.ID, ReleaseID: v.Release.ID, Name: v.Label, Media: v.Info, Display: frontend.VersionDisplay{ReleaseInfo: v.Release.Info}}
				if name := compactMediaBrowserName(detailMenuVariant(stored, v.Auto), "", used); name != names[n] {
					t.Fatalf("row %d of the page reads %q, want %q", n+1, name, names[n])
				}
			}
		})
	}
}
