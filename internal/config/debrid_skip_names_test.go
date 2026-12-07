package config

import (
	"strings"
	"testing"
)

func TestRealDebridSkipAddNamesProblem(t *testing.T) {
	many := make([]string, RealDebridSkipAddNamesMax+1)
	for i := range many {
		many[i] = "x"
	}
	for name, tc := range map[string]struct {
		names []string
		bad   bool
	}{
		"empty list":     {nil, false},
		"valid":          {[]string{"WEB-DL", " WEBRip ", "p.BluRay.DTS"}, false},
		"at the cap":     {many[:RealDebridSkipAddNamesMax], false},
		"too many":       {many, true},
		"empty entry":    {[]string{"WEB-DL", ""}, true},
		"blank entry":    {[]string{"   "}, true},
		"longest entry":  {[]string{strings.Repeat("é", RealDebridSkipAddNameMaxRune)}, false},
		"too long entry": {[]string{strings.Repeat("a", RealDebridSkipAddNameMaxRune+1)}, true},
	} {
		t.Run(name, func(t *testing.T) {
			problem := Debrid{RealDebridSkipAddNames: tc.names}.RealDebridSkipAddNamesProblem()
			if (problem != "") != tc.bad {
				t.Fatalf("problem = %q, want bad=%v", problem, tc.bad)
			}
		})
	}
}

func TestRealDebridSkippedAddName(t *testing.T) {
	d := Debrid{RealDebridSkipAddNames: []string{"", "  ", " WEB-DL ", "p.BluRay.DTS"}}
	for name, want := range map[string]string{
		"Movie.2024.1080p.WEB-DL-GRP":         " WEB-DL ",
		"movie.2024.1080p.web-dl-grp":         "", // capitals: matched only as written
		"Movie.2024.1080p.WEB.DL-GRP":         "",
		"Movie 2024 1080p WEB DL GRP":         "",
		"Movie.2024.1080p.BluRay.DTS-GRP":     "p.BluRay.DTS",
		"Movie.2024.UHD.BluRay.DTS-GRP":       "",
		"":                                    "",
		"Movie.2024.2160p.BluRay.REMUX-GROUP": "",
	} {
		if got := d.RealDebridSkippedAddName(name); got != want {
			t.Errorf("%q: got %q, want %q", name, got, want)
		}
	}
	if got := (Debrid{}).RealDebridSkippedAddName("Movie.WEB-DL"); got != "" {
		t.Fatalf("empty list matched %q", got)
	}
	if got := (Debrid{RealDebridSkipAddNames: []string{" "}}).RealDebridSkippedAddName("Movie 2024"); got != "" {
		t.Fatalf("blank entry matched %q", got)
	}
}

// publishedSkipAddNames is Debrid Media Manager's published list of names
// Real-Debrid refuses (14 October 2026), written in the list's convention:
// entries with a capital match only in that capitalization, lower-case
// entries in any capitalization.
var publishedSkipAddNames = []string{
	"WEB-DL", "WEB.x264", "WEB.H264",
	"webrip", "bdrip", "hdrip", "dvdrip", "hdtv.x264", "hdtv.xvid", "bluray.x264",
	"p.bluray.dts",
}

// Every example on the published list: refused names match an entry,
// accepted names match none.
func TestRealDebridSkippedAddNamePublishedList(t *testing.T) {
	d := Debrid{RealDebridSkipAddNames: publishedSkipAddNames}
	refused := []string{
		"Movie.2024.1080p.AMZN.WEB-DL.DDP5.1.H.264-FLUX",
		"Movie (2024) [1080p] [WEBRip] [5.1]",
		"Show.S01E01.1080p.NF.WEBRip.DD5.1.x265",
		"Show.S01E01.1080p.WEB.H264-SYLiX",
		"Show.S01E01.1080p.HDTV.x264-SYNCOPY",
		"Movie.2024.WEB-DLRip",
		"Movie.2024.PreDVDRip",
		"Movie 2024 1080p WEBRip DDP5 1",
		"Movie.2024.webrip",
		"Movie.2024.WEBRIP",
		"Movie.2024.BLURAY.X264",
		"Movie.2024.1080p.bluray.dts",
		"Movie.2024.2160p.BluRay.DTS-HD.MA.7.1.mkv",
	}
	accepted := []string{
		"Movie.2024.1080p.web-dl",
		"Movie.2024.1080p.Web-Dl",
		"Movie.2024.1080p.WEB-dl",
		"Movie.2024.1080p.WEB.X264",
		"Movie.2024.1080p.Web.x264",
		"Movie.2024.1080p.web.H264",
		"Show.S01E01.1080p.WEB.h264-EDITH",
		"Movie.2024.1080p.WEB.DL",
		"Movie.2024.1080p.WEBDL",
		"Movie 2024 1080p WEB DL",
		"Movie_2024_1080p_WEB_DL",
		"Movie.2024.1080p.WEB-Rip",
		"Movie.2024.BD-Rip",
		"Movie.2024.BluRay-x264",
		"Movie.2024.BluRay-DTS",
		"Movie.2024.WEB-x264",
		"Show S01E01 HDTV x264",
		"Movie.2002.BluRay.DTS-HD.MA.5.1",
		"Movie.2024.REMUX.BluRay.DTS",
		"Movie.2024.BluRay.1080p.DTS",
		"Movie.2024.BluRay.x265",
		"Movie.2024.WEB.h265",
		"Movie.2024.HDTV.h264",
		"Movie.2024.Blu-Ray.x264",
	}
	for _, name := range refused {
		if got := d.RealDebridSkippedAddName(name); got == "" {
			t.Errorf("refused %q: matched no entry", name)
		}
	}
	for _, name := range accepted {
		if got := d.RealDebridSkippedAddName(name); got != "" {
			t.Errorf("accepted %q: matched %q", name, got)
		}
	}
}
