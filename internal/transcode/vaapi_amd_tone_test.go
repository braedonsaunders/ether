package transcode

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestRadeonHDRUsesOneDownload(t *testing.T) {
	for _, tc := range []struct {
		name, vendor string
		vcn          int
		method       vaapiToneMethod
		simd         bool
		want         string
	}{
		{"copied Vulkan", "amd", 4, vaapiToneVulkan, true, "tonemapx="},
		{"copied Vulkan with scaling", "amd", 4, vaapiToneVulkanVPP, true, "tonemapx="},
		{"unsafe Main10", "amd", 3, vaapiToneVulkanVPP, true, "tonemapx="},
		{"without tonemapx", "amd", 4, vaapiToneVulkanVPP, false, "libplacebo="},
		{"OpenCL", "amd", 4, vaapiToneOpenCL, true, "tonemap_opencl="},
		{"VPP", "amd", 4, vaapiToneVPP, true, "tonemap_vaapi="},
		{"Intel", "intel", 4, vaapiToneVulkanVPP, true, "libplacebo="},
		{"Intel direct", "intel", 4, vaapiToneVulkanDirect, true, "hwmap=derive_device=vulkan"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := mustParse(t, "mkv_hevc_hdr10.json")
			s := baseSpec(info, core.Decision{Kind: core.DecisionTranscode, Container: ContainerFMP4, VideoCodec: "h264", ToneMap: true, MaxHeight: 1080, AudioCodec: "aac", AudioStream: 1, SubtitleStream: -1})
			s.Accel = core.HWAccel{Name: AccelVAAPI, Device: DefaultVAAPIDevice, Encoders: []string{"h264_vaapi"}}
			s.Features.drm = &drmGraphicsFacts{Vendor: tc.vendor, VCNMajor: tc.vcn}
			s.Features.filters["tonemapx"] = tc.simd
			s.Features.filters["scale_vaapi"] = true
			s.Features.vaapiToneMap = func(vaapiToneKey) vaapiToneMethod { return tc.method }
			m := &Manager{}
			m.guardDecode(&s, "")
			args := buildArgs(s)
			mustContain(t, args, tc.want, "-c:v h264_vaapi")
			if tc.want == "tonemapx=" {
				mustNotContain(t, args, "libplacebo", "vulkan")
				mustContain(t, args, "t=bt709:m=bt709:p=bt709")
				if tc.vcn == 3 {
					mustNotContain(t, args, "-hwaccel vaapi")
				} else {
					mustContain(t, args, "-hwaccel vaapi", "scale_vaapi=")
					graph := filterGraph(args)
					if strings.Index(graph, "scale_vaapi=") > strings.Index(graph, "tonemapx=") {
						t.Fatal(graph)
					}
				}
			}
		})
	}
}

func TestRadeonToneMapFallbackAndBitmap(t *testing.T) {
	info := mustParse(t, "mkv_hevc_hdr10.json")
	for i := range info.Streams {
		if info.Streams[i].Index == 4 {
			info.Streams[i].Codec = "hdmv_pgs_subtitle"
		}
	}
	st := toneCard(AccelVAAPI, func(st *hardwareState) {
		st.hw.Encoders = append(st.hw.Encoders, "hevc_vaapi")
		st.feat.drm = &drmGraphicsFacts{Vendor: "amd", VCNMajor: 4}
		st.feat.vaapiToneMap = func(vaapiToneKey) vaapiToneMethod { return vaapiToneVulkanVPP }
		for _, name := range []string{"tonemapx", "scale_vaapi", "overlay", "hwdownload", "hwupload", "scale", "format"} {
			st.feat.filters[name] = true
		}
	})
	t.Run("no Main10 encoder", func(t *testing.T) {
		caps := core.ClientCaps{HDR10: true, VideoCodecs: []string{"hevc", "h264"}}
		opts := core.DecideOptions{MaxHeight: 1080, MaxBitrateKbps: 8000, AudioStream: -1, SubtitleStream: -1}
		d := (&Manager{}).decideFor(st, info, caps, opts)
		if !d.ToneMap || !d.VAAPISDRFallback {
			t.Fatalf("no SDR fallback: %+v", d)
		}
		s := baseSpec(info, d)
		s.Accel, s.Features = st.hw, st.feat
		mustContain(t, buildArgs(s), "-c:v hevc_vaapi", "tonemapx=")
	})
	t.Run("Intel without a tone method", func(t *testing.T) {
		intel := toneCard(AccelVAAPI, func(st *hardwareState) {
			st.hw.Encoders = append(st.hw.Encoders, "hevc_vaapi")
			st.feat.drm = &drmGraphicsFacts{Vendor: "intel"}
			st.feat.vaapiToneMap = func(vaapiToneKey) vaapiToneMethod { return "" }
			st.feat.filters["tonemapx"] = true
		})
		d := (&Manager{}).decideFor(intel, info, core.ClientCaps{HDR10: true, VideoCodecs: []string{"hevc", "h264"}}, core.DecideOptions{MaxHeight: 1080, MaxBitrateKbps: 8000, AudioStream: -1, SubtitleStream: -1})
		if d.ToneMap || d.VAAPISDRFallback || d.VideoCodec != "hevc" {
			t.Fatalf("lost HEVC HDR: %+v", d)
		}
	})
	t.Run("PGS", func(t *testing.T) {
		s := baseSpec(info, core.Decision{Kind: core.DecisionTranscode, Container: ContainerFMP4, VideoCodec: "h264", MaxHeight: 1080, AudioStream: 1, AudioCopy: true, SubtitleStream: 4, BurnSubtitles: true, ToneMap: true})
		s.Accel, s.Features = st.hw, st.feat
		args := buildArgs(s)
		g := filterGraph(args)
		if at := strings.Index(g, "scale_vaapi=w=1920:h=1080"); at < 0 || at > strings.Index(g, "tonemapx=") || !strings.Contains(g, "[0:4]scale=1920:1080[sub]") {
			t.Fatalf("full canvas: %s", g)
		}
		mustContain(t, args, "[base][sub]overlay", "-c:v h264_vaapi")
	})
}
