package resolver

import (
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

// A doubted copy of a film doesn't play by itself, and what Radarr took doesn't
// either. Somebody who picks exactly this copy gets it, and so does the owner's pin.
func TestOwnerPinPassesTheDateRules(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	for name, dates := range map[string]func(*core.Title){
		releasepolicy.PostedBeforeHomeRelease: func(title *core.Title) {
			title.Released, title.HomeReleaseChecked, title.TheatricalReleaseKnown = now.AddDate(0, 0, -7), true, true
		},
		releasepolicy.PostedBeforeScreening: func(title *core.Title) {
			title.Released, title.FirstPublicScreening = now.AddDate(0, 0, 7), now.AddDate(0, 0, 7)
		},
	} {
		for _, fallback := range []bool{false, true} {
			title := matrixTitle()
			title.Year = 2026
			dates(title)
			copyOf := func(id string) core.Release {
				r := withParsed(rel(id, "The.Signal.2026.1080p.WEB-DL.H.264-"+id, 8000))
				r.PubDate = now.AddDate(0, 0, -2)
				if name == releasepolicy.PostedBeforeScreening {
					r.Name = "The.Signal.2026.1080p.H.264-" + id
					r = withParsed(r)
				}
				return r
			}
			s := New(&fakeIndexer{releases: []core.Release{copyOf("AAA"), copyOf("BBB")}}, fakeHealth{}, nil, testCfg(), Options{Now: func() time.Time { return now }})
			req := core.ResolveRequest{Title: title, Client: webCaps()}
			if res, err := s.Resolve(t.Context(), req); err == nil {
				t.Fatalf("%s: %s played without a pin", name, res.Release.ID)
			}
			pick := req
			pick.Prefer = "BBB"
			if res, err := s.Resolve(t.Context(), pick); err != nil || res.Release.ID != "BBB" {
				t.Fatalf("%s: a viewer's pick didn't play: %v", name, err)
			}
			if _, err := s.PinWithFallback(t.Context(), title.Key, "", copyOf("BBB"), ArrPinNote, true); err != nil {
				t.Fatal(err)
			}
			if res, err := s.Resolve(t.Context(), req); err == nil {
				t.Fatalf("%s: Radarr's grab %s played", name, res.Release.ID)
			}
			if _, err := s.PinWithFallback(t.Context(), title.Key, "", copyOf("BBB"), "", fallback); err != nil {
				t.Fatal(err)
			}
			if res, err := s.Resolve(t.Context(), req); err != nil || res.Release.ID != "BBB" {
				t.Fatalf("%s, fallback %v: the pinned copy did not play: %v", name, fallback, err)
			}
			found, err := s.SearchReleases(t.Context(), title, SearchOptions{})
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"AAA", "BBB"} {
				i := slices.IndexFunc(found.Releases, func(r ConsoleRelease) bool { return r.Release.ID == id })
				if i < 0 || found.Releases[i].Rejected != (id == "AAA") {
					t.Errorf("%s, fallback %v: %s in Availability: %+v", name, fallback, id, found.Releases)
				}
			}
			_ = s.Close()
		}
	}
}
