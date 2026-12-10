package releaseparse

import "testing"

func TestStreamingService(t *testing.T) {
	for name, want := range map[string]string{
		"The.Show.S01E01.1080p.AMZN.WEB-DL.DDP5.1.H.264-GRP":     "AMZN",
		"Movie.2021.2160p.ATVP.WEB-DL.DDP5.1.Atmos.DV.H.265-GRP": "ATVP",
		"Movie.2021.NF.WEB-DL.1080p.DDP5.1.H.264-GRP":            "NF",
		"Show.S02E03.1080p.WEB-DL.APTV+.DDP5.1.H.264-GRP.mkv":    "APTV+",
		"Movie.2021.1080p.WEB-DL.DDP5.1.H.264-GRP":               "",
		"Mad.Max.1979.1080p.WEB-DL.DD5.1.H.264-GRP":              "",
		"Stan.and.Ollie.2018.1080p.BluRay.x264-GRP":              "",
		"Movie.2021.1080p.WEB-DL.DDP5.1.H.264-NF":                "",
		"Movie.2021.1080p.WEB-DL.DDP5.1.H.264-NF.mkv":            "",
	} {
		if got := StreamingService(name, Parse(name).Group); got != want {
			t.Errorf("StreamingService(%q) = %q, want %q", name, got, want)
		}
	}
}
