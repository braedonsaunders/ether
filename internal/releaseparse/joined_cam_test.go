package releaseparse

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestCinemaTagJoinedToTheResolution(t *testing.T) {
	for _, tc := range []struct {
		name   string
		height int
		native core.NativeSource
	}{
		{"movie.name.3.2026.1080pcam.x264-grp", 1080, ""},
		{"Movie Name 2026 720pCAM x264-GRP", 720, ""},
		{"Movie.Name.2026.1080pCAM-GRP", 1080, ""},
		{"Movie.Name.2026.1080pCAM", 1080, ""},
		{"Movie.Name.2026.[1080pCAM].x264-GRP", 1080, ""},
		{"Movie.Name.2026.480pCAMRip.x264-GRP", 480, ""},
		{"Movie.Name.2026.1080pHDCAM.x264-GRP", 1080, ""},
		{"Movie.Name.2026.1080pHQCAM.x264-GRP", 1080, ""},
		{"Movie.Name.2026.1080pTS.x264-GRP", 1080, core.NativeSourceTelesync},
		{"Movie.Name.2026.1080pHDTS.x264-GRP", 1080, core.NativeSourceTelesync},
		{"Movie.Name.2026.720pTSRip.x264-GRP", 720, core.NativeSourceTelesync},
		{"Movie.Name.2026.1080pTELESYNC.x264-GRP", 1080, core.NativeSourceTelesync},
		{"Movie.Name.2026.720pHDTC.x264-GRP", 720, core.NativeSourceTelecine},
		{"Movie.Name.2026.720pTC.x264-GRP", 720, core.NativeSourceTelecine},
		// A cinema tag outranks a WEB claim, as it does standing alone.
		{"Movie.Name.2026.1080pCAM.WEB-DL.x264-GRP", 1080, ""},
		{"Movie.Name.2026.1080pHDTS.WEB-DL.x264-GRP", 1080, core.NativeSourceTelesync},
		{"Movie.Name.2026.1080pTCRip.WEB-DL.x264-GRP", 1080, core.NativeSourceTelecine},
	} {
		got := Parse(tc.name)
		if got.Source != core.SourceCam || got.Height != tc.height || got.NativeSource != tc.native {
			t.Errorf("%s: source=%q height=%d native=%q; want cam %d %q", tc.name, got.Source, got.Height, got.NativeSource, tc.height, tc.native)
		}
	}
	for _, name := range []string{
		"Movie.Name.2021.1080p.WEB-DL.x264-CAMELOT",
		"Movie.Name.2021.1080pCamelot.WEB-DL.x264-GRP",
		"Movie.Name.2021.1080p.WEB-DL.x264-GRP.ts",
		"1080pCAM.Movie.2021.1080p.WEB-DL.x264-GRP",
	} {
		if got := Parse(name).Source; got != core.SourceWEBDL {
			t.Errorf("%s: source=%q, want web-dl", name, got)
		}
	}
}

// A bare TS also means "transport stream", so joined to the resolution it gives
// way to any other source, as it does standing alone. No cinema copy is
// interlaced.
func TestJoinedTagThatIsNoCinemaCopy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source core.Source
	}{
		{"Show.S01E02.1080iTS.HDTV-GRP", core.SourceHDTV},
		{"Show.S01E02.1080pTS.HDTV-GRP", core.SourceHDTV},
		{"Movie.2019.1080pTS.WEB-DL-GRP", core.SourceWEBDL},
		{"Movie.2019.1080p.TS.WEB-DL-GRP", core.SourceWEBDL},
		{"Movie.2019.1080pTC.BluRay.x264-GRP", core.SourceBluRay},
		{"Show.S01E02.1080iTS.H264-GRP", core.SourceUnknown},
		{"Show.S01E02.1080iCAM.H264-GRP", core.SourceUnknown},
	} {
		if got := Parse(tc.name); got.Source != tc.source || got.NativeSource != "" {
			t.Errorf("%s: source=%q native=%q, want %q and none", tc.name, got.Source, got.NativeSource, tc.source)
		}
	}
}
