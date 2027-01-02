package app

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/collections"
)

// #1742: Radarr and Sonarr report a file's codec and bit depth, not its
// profile or pixel format. The stored facts keep exactly what Arr reported,
// in ffprobe's codec names, and leave the other two unknown.
func TestLocalArrFileVideoFacts(t *testing.T) {
	for _, tc := range []struct {
		arrCodec string
		depth    int
		codec    string
	}{
		{"x265", 10, "hevc"},
		{"HEVC", 10, "hevc"},
		{"h265", 8, "hevc"},
		{"x264", 8, "h264"},
		{"AVC", 8, "h264"},
		{"AV1", 10, "av1"},
		{"VP9", 8, "vp9"},
		{"MPEG2", 8, "mpeg2video"},
		{"XviD", 8, "mpeg4"},
		{"VC1", 8, "vc1"},
	} {
		file := collections.ArrFile{ID: 7, Path: "/media/Film (2024)/film.mkv", Size: 40 << 30,
			MediaInfo: &collections.ArrFileMediaInfo{VideoCodec: tc.arrCodec, VideoBitDepth: tc.depth,
				Width: 3840, Height: 2160, VideoDynamicRangeType: "HDR10", VideoDynamicRange: "HDR"}}
		indexed := localArrFile("radarr", "http://radarr.invalid", file, 120)
		v := indexed.Info.Video()
		if v == nil || v.Codec != tc.codec || v.BitDepth != tc.depth || v.Profile != "" || v.PixelFormat != "" {
			t.Fatalf("%s %d-bit: video facts %+v", tc.arrCodec, tc.depth, v)
		}
	}
}

// Radarr and Sonarr name Dolby Vision by what lies beneath it. "DV" alone is a picture
// that is nothing without Dolby Vision, though their plain range says HDR for it too.
func TestLocalArrFileDynamicRange(t *testing.T) {
	for _, tc := range []struct {
		kind, plain string
		transfer    string
		dolby, plus bool
	}{
		{"DV", "HDR", "", true, false},
		{"DV HDR10", "HDR", "smpte2084", true, false},
		{"DV HDR10Plus", "HDR", "smpte2084", true, true},
		{"DV HLG", "HDR", "arib-std-b67", true, false},
		{"DV SDR", "HDR", "bt709", true, false},
		{"HDR10", "HDR", "smpte2084", false, false},
		{"HDR10Plus", "HDR", "smpte2084", false, true},
		{"HLG", "HDR", "arib-std-b67", false, false},
		{"PQ", "HDR", "smpte2084", false, false},
		{"", "HDR", "smpte2084", false, false},
		{"", "", "", false, false},
	} {
		indexed := localArrFile("radarr", "http://radarr.invalid", collections.ArrFile{ID: 7, Path: "/media/Film (2024)/film.mkv", Size: 40 << 30,
			MediaInfo: &collections.ArrFileMediaInfo{VideoCodec: "h265", VideoBitDepth: 10, Width: 3840, Height: 2160,
				VideoDynamicRangeType: tc.kind, VideoDynamicRange: tc.plain}}, 120)
		v := indexed.Info.Video()
		if v == nil || v.ColorTransfer != tc.transfer || v.DolbyVision != tc.dolby || (v.HDR10Plus != nil) != tc.plus {
			t.Errorf("type %q, range %q: %+v", tc.kind, tc.plain, v)
		}
	}
}
