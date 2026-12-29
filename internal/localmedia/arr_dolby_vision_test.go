package localmedia_test

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia"
)

// Radarr says "Dolby Vision", not which one. A play reads such a file itself, however old
// the stored row is; with every other picture Radarr's facts do.
func TestPlayReadsDolbyVisionThatRadarrOnlyNames(t *testing.T) {
	for name, tc := range map[string]struct {
		dolby   bool
		profile int
		stored  bool
	}{
		"no Dolby Vision":  {stored: true},
		"Dolby Vision":     {dolby: true},
		"with its profile": {dolby: true, profile: 5, stored: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newChangedFile(t, true)
			file := f.file()
			probe, ok := localmedia.ParseProbe(file.Probe)
			if !ok || !file.ArrManaged() {
				t.Fatalf("not a file with Radarr's facts: %+v", file)
			}
			v := probe.Info.Video()
			v.DolbyVision, v.DolbyVisionProfile, v.ColorTransfer = tc.dolby, tc.profile, "smpte2084"
			raw, err := probe.Marshal()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.db.ExecContext(t.Context(), `UPDATE local_files SET probe=?`, string(raw)); err != nil {
				t.Fatal(err)
			}
			rels, err := f.svc.LocalReleases(t.Context(), localmedia.IdentityFromIDs(core.IDs{TMDB: 603}, "movie"), -1, 0)
			if err != nil || len(rels) != 1 {
				t.Fatalf("releases %+v, %v", rels, err)
			}
			if info, stored := f.svc.ArrPlaybackFacts(t.Context(), rels[0]); stored != tc.stored {
				t.Errorf("Radarr's facts play = %t, want %t: %+v", stored, tc.stored, info)
			}
			if info, stored, err := f.runner.ProbeDeferredRelease(t.Context(), rels[0], true); err != nil || stored != tc.stored {
				t.Errorf("the facts on first use = %t, %v, want %t: %+v", stored, err, tc.stored, info)
			}
			if info, ok := f.svc.ReleaseMediaInfo(t.Context(), rels[0]); !ok || info.Video().DolbyVision != tc.dolby {
				t.Errorf("the page shows %+v, %t", info, ok)
			}
		})
	}
}
