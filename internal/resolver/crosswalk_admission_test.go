package resolver

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func TestCrosswalkAdmissionKeepsOnlyProvenCoordinates(t *testing.T) {
	display := core.EpisodeNumber{Season: 1, Episode: 2}
	scene := core.EpisodeNumber{Season: 2, Episode: 3}
	title := &core.Title{Type: core.TypeEpisode, ShowTitle: "Octonauts", Season: display.Season, Episode: display.Episode}
	req := core.SearchRequest{Type: core.TypeEpisode, Title: title.ShowTitle, Season: display.Season, Episode: display.Episode, IDs: core.IDs{TMDB: 123}}
	unknown := core.ReleaseNumbering{Crosswalk: &core.EpisodeCrosswalkMatch{}, PackTargetsKnown: true}

	for _, tc := range []struct {
		name, release string
		evidence      core.ReleaseNumbering
		translation   core.ReleaseNumbering
		admit         bool
	}{
		{"unknown display position", "Octonauts.S01E02.1080p.WEB-DL", unknown, core.ReleaseNumbering{}, false},
		{"proven same order", "Octonauts.S01E02.1080p.WEB-DL", core.ReleaseNumbering{}, core.ReleaseNumbering{}, true},
		{"explicit group", "Octonauts.S02E03.1080p.WEB-DL", unknown, core.ReleaseNumbering{Explicit: true, Aliases: []core.EpisodeNumber{scene}}, true},
		{"automatic translation", "Octonauts.S02E03.1080p.WEB-DL", unknown, core.ReleaseNumbering{Aliases: []core.EpisodeNumber{scene}, PackTargets: []core.EpisodeNumber{scene}}, true},
		{"normal canonical pack", "Octonauts.S01.1080p.WEB-DL", core.ReleaseNumbering{}, core.ReleaseNumbering{}, true},
		{"unknown display pack", "Octonauts.S01.1080p.WEB-DL", unknown, core.ReleaseNumbering{}, false},
		{"automatic translated pack", "Octonauts.S02.1080p.WEB-DL", unknown, core.ReleaseNumbering{Aliases: []core.EpisodeNumber{scene}, PackTargets: []core.EpisodeNumber{scene}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &Service{
				episodeCrosswalk: func(context.Context, core.SearchRequest, bool) (core.ReleaseNumbering, error) {
					return tc.evidence, nil
				},
				episodeNumbering: func(context.Context, core.SearchRequest, bool) (core.ReleaseNumbering, error) {
					return tc.translation, nil
				},
			}
			n := svc.explicitNumberedRequest(t.Context(), req)
			if !tc.translation.Explicit {
				n = svc.numberedRequest(t.Context(), n, false)
			}
			release := core.Release{Name: tc.release, Info: releaseparse.Parse(tc.release), Protocol: core.ProtocolTorrent}
			if reason := rejectIdentity(withTarget(release, n), title, n, ""); (reason == "") != tc.admit {
				t.Fatalf("admission reason %q, want admitted=%t, request %+v", reason, tc.admit, n)
			}
		})
	}
}
