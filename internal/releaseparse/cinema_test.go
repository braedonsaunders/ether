package releaseparse

import "testing"

func TestNamesCinema(t *testing.T) {
	for name, want := range map[string]bool{
		"Paper.Harbour.2030.1080p.WEB-DL.H264-GRP":       false,
		"Paper.Harbour.2030.2160p.BluRay.REMUX.HEVC-GRP": false,
		"Paper.Harbour.2030.1080p.DTS-HD.x264-SCRIPT":    false,
		"Paper.Harbour.2030.HDCAM.x264-GRP":              true,
		"Paper.Harbour.2030.1080p.TC.WEB-DL.x264-GRP":    true,
		"Paper.Harbour.2030.1080p.WEB-DL.TS.x264-GRP":    true,
		"Paper Harbour (2030) [TS] 1080p WEBRip":         true,
		"Paper.Harbour.TS.1080p.WEB-DL":                  true,
		"Paper.Harbour.2030.HD-TS.1080p.WEB.h264-GRP":    true,
		"Paper.Harbour.2030.HQ.CAM.WEB-DL":               true,
		"Paper.Harbour.CAM2DVD.x264-GRP":                 true,
		"Paper.Harbour.TS2DVD.DVDRip.x264-GRP":           true,
		"Paper.Harbour.TC2DVD-GRP":                       true,
		"Paper.Harbour.2030.WEB-DL.1080p.SCREENER-GRP":   true,
		"Paper.Harbour.2030.R5.WEB-DL-GRP":               true,
		"Paper.Harbour.2030.1080p.WEB-DL.MD.x264-GRP":    true, // as Parse has it
	} {
		if got := NamesCinema(name, "Paper Harbour"); got != want {
			t.Errorf("%s: %t", name, got)
		}
	}
	if NamesCinema("The.Cam.2030.1080p.WEB-DL.H264-GRP", "The Cam") || !NamesCinema("The.Cam.2030.1080p.TS.WEB-DL.H264-GRP", "The Cam") {
		t.Error("a word of the title")
	}
}
