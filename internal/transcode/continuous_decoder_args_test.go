package transcode

import (
	"net/url"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"slices"
	"testing"
)

func TestLiveDecoderInputArgsSetsHLSFormatBeforeLiveStartIndex(t *testing.T) {
	u, err := url.Parse("http://127.0.0.1:8080/relay/stream")
	if err != nil {
		t.Fatal(err)
	}
	args := liveDecoderInputArgs(DecoderRequest{InputFormat: "hls"}, u)
	idx := slices.Index(args, "-live_start_index")
	if idx < 2 || args[idx-2] != "-f" || args[idx-1] != "hls" {
		t.Fatalf("expected -f hls immediately before -live_start_index, got %v", args)
	}
	rw := slices.Index(args, "-rw_timeout")
	if rw < 0 || rw+1 >= len(args) || args[rw+1] != "5000000" {
		t.Fatalf("expected 5s rw_timeout for HLS, got %v", args)
	}

	tsArgs := liveDecoderInputArgs(DecoderRequest{InputFormat: "mpegts"}, u)
	tsRW := slices.Index(tsArgs, "-rw_timeout")
	if tsRW < 0 || tsRW+1 >= len(tsArgs) || tsArgs[tsRW+1] != "30000000" {
		t.Fatalf("expected 30s rw_timeout for tapped MPEG-TS loopback stream, got %v", tsArgs)
	}
}

func TestLiveHardwareDecoderArgs(t *testing.T) {
	feat := features{
		hwaccels: map[string]bool{"qsv": true, "vaapi": true, "cuda": true, "videotoolbox": true, "d3d11va": true, "dxva2": true},
		filters: map[string]bool{"hwdownload": true, "vpp_qsv": true, "deinterlace_vaapi": true, "scale_vaapi": true, "pad_vaapi": true,
			"bwdif_cuda": true, "scale_cuda": true, "pad_cuda": true, "bwdif_videotoolbox": true, "scale_vt": true, "bwdif_d3d11": true, "scale_d3d11": true},
		scaleVTFormat: true,
	}
	for _, tc := range []struct {
		name, route, surface, scale, deinterlace, pad string
	}{
		{AccelQSV, "qsv", "qsv", "vpp_qsv=w=", ":deinterlace=advanced:rate=field", ",pad="},
		{AccelVAAPI, "vaapi", "vaapi", "scale_vaapi=w=", "deinterlace_vaapi=mode=motion_adaptive:rate=field:auto=1", ",pad_vaapi="},
		{AccelNVENC, "cuda", "cuda", "scale_cuda=w=", "bwdif_cuda=mode=send_field:deint=interlaced", ",pad_cuda="},
		{AccelVideoToolbox, "videotoolbox", "videotoolbox_vld", "scale_vt=w=", "bwdif_videotoolbox=mode=send_field:deint=interlaced", ",pad="},
		{AccelAMF, "d3d11va", "d3d11", "scale_d3d11=width=", "bwdif_d3d11=mode=send_field:deint=interlaced", ",pad="},
		{AccelAMF, "dxva2", "dxva2_vld", ",scale=w=", liveCPUDeinterlace, ",pad="},
	} {
		t.Run(tc.name+"/"+tc.route, func(t *testing.T) {
			hw := core.HWAccel{Name: tc.name, AMFDeinterlace: "bwdif_d3d11"}
			if tc.name == AccelQSV || tc.name == AccelVAAPI {
				hw.Device = DefaultVAAPIDevice
			}
			for _, interlaced := range []bool{false, true} {
				f := RawFormat{Width: 1920, Height: 1080, FPSNum: 25, FPSDen: 1}
				if interlaced {
					f.Width, f.Height, f.FPSNum = 1280, 720, 50
				}
				r := DecoderRequest{Live: true, InputURL: "http://127.0.0.1:8080/relay/stream", InputFormat: "mpegts", Format: f,
					InputVideo: &core.StreamInfo{Codec: "h264", Width: 1920, Height: 1080, Interlaced: interlaced, ProbedInterlaced: &interlaced}}
				u, err := url.Parse(r.InputURL)
				if err != nil {
					t.Fatal(err)
				}
				m := (&Manager{}).setTestState(hardwareState{hw: hw, feat: feat})
				graph := liveHardwareGraph(hw, feat, r, tc.route)
				args := m.continuousDecoderArgs(r, u, graph, "tcp://127.0.0.1:19001", "tcp://127.0.0.1:19002")
				joined := strings.Join(args, " ")
				vf := args[slices.Index(args, "-vf")+1]
				for _, arg := range []string{tc.scale, tc.pad, "hwdownload,format=nv12", "showinfo=checksum=0", "setpts=N*", "max(2,2*trunc("} {
					if !strings.Contains(vf, arg) {
						t.Errorf("filter graph missing %q: %s", arg, vf)
					}
				}
				if strings.Count(vf, "hwdownload") != 1 || (strings.Contains(vf, tc.deinterlace) != interlaced) {
					t.Errorf("wrong field processing or transfers for interlaced=%t: %s", interlaced, vf)
				}
				for _, arg := range []string{"-hwaccel " + tc.route + " -hwaccel_output_format " + tc.surface, "-pix_fmt yuv420p -c:v rawvideo -threads:v 1 -fps_mode passthrough", "ashowinfo,aresample=48000:async=1"} {
					if !strings.Contains(joined, arg) {
						t.Errorf("expected %q in %s", arg, joined)
					}
				}
				fallback := liveHardwareGraph(hw, features{}, r, tc.route)
				if len(fallback.input) != 0 || !strings.Contains(liveDecoderVideoFilter(f, fallback), liveCPUDeinterlace+",scale=") {
					t.Fatalf("missing capabilities must select the original CPU decoder graph: %+v", fallback)
				}
			}
		})
	}
}
