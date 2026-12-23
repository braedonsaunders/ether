package transcode

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestLibraryDecodeConvertsOnlyAnHDRBase(t *testing.T) {
	st := *emptyHardwareState
	st.feat = features{filters: map[string]bool{"tonemapx": true}}
	reported := true
	dv := func(profile, compatibility int, transfer string) *core.StreamInfo {
		return &core.StreamInfo{Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, DolbyVision: true, DolbyVisionProfile: profile, DolbyVisionCompatibilityID: compatibility,
			DolbyVisionBLCompatibilityIDPresent: &reported, ColorTransfer: transfer}
	}
	plain := func(transfer string) *core.StreamInfo {
		return &core.StreamInfo{Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, ColorTransfer: transfer}
	}
	for name, tc := range map[string]struct {
		v        *core.StreamInfo
		ok, tone bool
		tagged   string
	}{
		"SDR":                       {plain("bt709"), true, false, ""},
		"SDR without tags":          {plain(""), true, false, ""},
		"HDR10":                     {plain("smpte2084"), true, true, ""},
		"HLG":                       {plain("arib-std-b67"), true, true, ""},
		"DV 8.1 without tags":       {dv(8, 1, ""), true, true, "smpte2084"},
		"DV 8.2, SDR base, no tags": {dv(8, 2, ""), true, false, ""},
		"DV 8.4 without tags":       {dv(8, 4, ""), true, true, "arib-std-b67"},
		"DV 7":                      {dv(7, 6, "smpte2084"), true, true, ""},
		"DV 5 has no base to show":  {dv(5, 0, ""), false, false, ""},
	} {
		plan, err := planLibraryDecode(&st, DecoderRequest{Format: RawFormat{Width: 3840, Height: 2160, FPSNum: 30, FPSDen: 1}, InputVideo: tc.v})
		if (err == nil) != tc.ok {
			t.Errorf("%s: %v, want ok=%v", name, err, tc.ok)
			continue
		}
		if got := strings.Contains(plan.filter, "tonemapx"); got != tc.tone {
			t.Errorf("%s: tone mapped %v, want %v (%s)", name, got, tc.tone, plan.filter)
		}
		if got := strings.HasPrefix(plan.filter, "setparams="); got != (tc.tagged != "") || !strings.Contains(plan.filter, tc.tagged) {
			t.Errorf("%s: input tags in %s, want %q", name, plan.filter, tc.tagged)
		}
	}
}

func TestVAAPIConvertsHDROnTheProcessor(t *testing.T) {
	f := features{filters: map[string]bool{"tonemap_vaapi": true, "tonemap_cuda": true}}
	if _, ok := gpuLibraryTone(f, AccelVAAPI, []string{"scale_vaapi=w=1:h=1:format=p010le"}); ok {
		t.Fatal("trusted a VAAPI driver to convert HDR")
	}
	if _, ok := gpuLibraryTone(f, "cuda", []string{"scale_cuda=w=1:h=1:format=p010le"}); !ok {
		t.Fatal("NVIDIA converts HDR on the card")
	}
}
