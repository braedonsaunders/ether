package transcode

import (
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestSlowStretchLeavesTheChannelOnTheCard(t *testing.T) {
	state := &LiveDecodeState{}
	d := &liveHardwareDecoder{manager: &Manager{}, request: DecoderRequest{LiveDecode: state}}
	for _, dec := range []*continuousDecoder{{}, {hardwareFault: make(chan struct{})}} {
		d.current.Store(dec)
		if d.RetrySlowLiveVideo() || state.FallbackReason() != "" {
			t.Fatal("a slow decoder asked for another one")
		}
	}
}

func TestSlowUHDReadStaysOnCard(t *testing.T) {
	for _, scan := range []string{"progressive", "tt"} {
		state := &LiveDecodeState{}
		req := DecoderRequest{Live: true, LiveDecode: state, InputVideo: &core.StreamInfo{Codec: "hevc", Width: 3840, Height: 2160, FrameRate: 50, FieldOrder: scan}, Format: RawFormat{Width: 1920, Height: 1080, FPSNum: 50, FPSDen: 1}}
		if scan == "tt" {
			req.InputVideo.FrameRate, req.InputVideo.Interlaced = 25, true
		}
		d := &liveHardwareDecoder{request: req, accel: core.HWAccel{Name: AccelVAAPI}}
		d.current.Store(&continuousDecoder{hardwareFault: make(chan struct{})})
		if !d.RetrySlowLiveVideo() || d.RetrySlowLiveVideo() || state.FallbackReason() != "" {
			t.Fatal("expected one lighter read on the same card")
		}
		feat := features{hwaccels: map[string]bool{"vaapi": true}, filters: map[string]bool{"scale_vaapi": true, "deinterlace_vaapi": true, "hwdownload": true}}
		graph := liveHardwareGraph(d.accel, feat, req, AccelVAAPI)
		filter := liveDecoderVideoFilter(req.Format, graph, req.InputVideo)
		if argValue(graph.input, "-hwaccel") != "vaapi" || !strings.Contains(filter, "fps=50/2,scale_vaapi=") || !strings.HasSuffix(filter, "fps=50/1") || strings.Contains(filter, "rate=field") {
			t.Fatalf("heavy path still in use: %v %s", graph.input, filter)
		}
		if scan == "progressive" && argValue(graph.input, "-skip_frame") != "noref" {
			t.Fatal("unreferenced pictures still decoded")
		}
		req.LiveDecode = &LiveDecodeState{}
		if graph := liveHardwareGraph(d.accel, feat, req, AccelVAAPI); hasArg(graph.input, "-skip_frame") {
			t.Fatal("another channel inherited the lighter read")
		}
	}
}

func TestLiveFramePTSUsesExactTicks(t *testing.T) {
	const log = "[Parsed_showinfo_4 @ 0x1] n:  10 pts: 2500001 pts_time:100000"
	got := liveLogStamps(log)
	if want := 100000*time.Second + 40*time.Millisecond; len(got) != 1 || got[0].sound || got[0].at(1, 25) != want {
		t.Fatalf("source timestamp = %v, want %v", got, want)
	}
}

// The lines are ffmpeg 9.1's own: its picture and sound filters wrote at once.
func TestEveryStampInTheLogIsRead(t *testing.T) {
	const picture = "n: 212 pts:    212 pts_time:8.48    duration:      1 duration_time:0.04    fmt:yuv420p cl:unspecified sar:1/1 s:128x72 i:P iskey:1 type:I "
	const sound = "n:358 pts:398995 pts_time:8.312396 fmt:s16 channels:2 chlayout:"
	const older = "n:1 pts:1024 pts_time:0.0213333 pos:-1 fmt:s16 channels:2 chlayout:"
	for name, tc := range map[string]struct {
		line string
		want []logStamp
	}{
		"a picture":                      {"[Parsed_showinfo_1 @ 0x1] " + picture, []logStamp{{212, false}}},
		"a sound block":                  {"[Parsed_ashowinfo_2 @ 0x2] " + sound + "stereo rate:48000 nb_samples:1114 checksum:625EBFA4 plane_checksums: [ 625EBFA4 ]", []logStamp{{398995, true}}},
		"a picture inside a sound block": {"[Parsed_ashowinfo_2 @ 0x2] " + sound + "stereo rate:48000 nb_samples:1114 checksum:625EBFA4 plane_checksums: [ 625EBFA4 " + picture, []logStamp{{398995, true}, {212, false}}},
		"a picture right behind":         {"[Parsed_ashowinfo_2 @ 0x2] " + sound + picture + "stereo rate:48000", []logStamp{{398995, true}, {212, false}}},
		"sound inside a picture":         {"[Parsed_showinfo_1 @ 0x1] " + picture + sound + "stereo rate:48000", []logStamp{{212, false}, {398995, true}}},
		"a picture inside a warning":     {"[h264 @ 0x3] concealing " + picture, []logStamp{{212, false}}},
		"a picture without a time":       {"[Parsed_showinfo_1 @ 0x1] n:   3 pts:  NOPTS pts_time:NOPTS   duration:      0 fmt:yuv420p", []logStamp{{-1, false}}},
		"an older ffmpeg's picture":      {"[Parsed_showinfo_1 @ 0x1] n:   3 pts:      3 pts_time:0.12 pos:  4711 fmt:yuv420p sar:1/1", []logStamp{{3, false}}},
		"an older ffmpeg's sound":        {"[Parsed_ashowinfo_2 @ 0x2] " + older + "stereo rate:48000 nb_samples:1024 checksum:625EBFA4 plane_checksums: [ 625EBFA4 ]", []logStamp{{1024, true}}},
		"a picture inside that":          {"[Parsed_ashowinfo_2 @ 0x2] " + older + "n:   3 pts:      3 pts_time:0.12    pos:     4711 fmt:yuv420p sar:1/1 s:128x72 stereo rate:48000", []logStamp{{1024, true}, {3, false}}},
		"that inside a picture":          {"[Parsed_showinfo_1 @ 0x1] n:   3 pts:      3 pts_time:0.12    pos:       -1 fmt:yuv420p sar:1/1 " + older + "stereo", []logStamp{{3, false}, {1024, true}}},
		"two pictures inside sound":      {"[Parsed_ashowinfo_2 @ 0x2] " + sound + picture + "stereo " + picture + "rate:48000", []logStamp{{398995, true}, {212, false}, {212, false}}},
		"a title that looks like it":     {"    service_name    : pts: 5 pts_time:5 n: x pts: 7 pts_time:7", nil},
		"a stamp cut short":              {"[Parsed_showinfo_1 @ 0x1] n: 212 pts:    212", nil},
		"no stamp":                       {"frame= 212 fps= 25 q=-0.0 size=1 time=00:00:08.48 bitrate=1 speed=1x", nil},
	} {
		if got := liveLogStamps(tc.line); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
		// However the reads cut the log, every stamp comes once.
		log := tc.line + "\r\n" + tc.line + "\n"
		for cut := range len(log) {
			for _, second := range []int{cut, (cut + len(log)) / 2} {
				var got []logStamp
				w := &lineWriter{fn: func(line string) { got = append(got, liveLogStamps(line)...) }}
				for _, piece := range []string{log[:cut], log[cut:second], log[second:]} {
					_, _ = w.Write([]byte(piece))
				}
				if want := append(slices.Clone(tc.want), tc.want...); !slices.Equal(got, want) {
					t.Fatalf("%s, cut at %d and %d: %v, want %v", name, cut, second, got, want)
				}
			}
		}
	}
}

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
		{AccelVAAPI, "vaapi", "vaapi", "scale_vaapi=w=", "deinterlace_vaapi=mode=motion_adaptive:rate=field:auto=1", ",pad="},
		{AccelNVENC, "cuda", "cuda", "scale_cuda=w=", "bwdif_cuda=mode=send_field:deint=interlaced", ",pad_cuda="},
		{AccelVideoToolbox, "videotoolbox", "videotoolbox_vld", "scale_vt=w=", "bwdif_videotoolbox=mode=send_field:deint=interlaced", ",pad="},
		{AccelAMF, "d3d11va", "d3d11", "scale_d3d11=width=", "bwdif_d3d11=mode=send_field:deint=interlaced", ",pad="},
		{AccelQSV, "d3d11va", "d3d11", ",scale=w=", liveCPUDeinterlace, ",pad="},
		{AccelAMF, "dxva2", "dxva2_vld", ",scale=w=", liveCPUDeinterlace, ",pad="},
	} {
		t.Run(tc.name+"/"+tc.route, func(t *testing.T) {
			hw := core.HWAccel{Name: tc.name, AMFDeinterlace: "bwdif_d3d11"}
			if tc.name == AccelQSV || tc.name == AccelVAAPI {
				hw.Device = DefaultVAAPIDevice
			}
			interlaced, progressive := true, false
			for _, scan := range []struct {
				name       string
				video      *core.StreamInfo
				interlaced bool
			}{
				{"no probe", nil, false},
				{"empty field order", &core.StreamInfo{}, false},
				{"unknown field order", &core.StreamInfo{FieldOrder: "unknown"}, false},
				{"only legacy flag", &core.StreamInfo{Interlaced: true}, false},
				{"progressive", &core.StreamInfo{FieldOrder: "progressive", ProbedInterlaced: &progressive}, false},
				{"probed interlaced", &core.StreamInfo{ProbedInterlaced: &interlaced}, true},
				{"tt", &core.StreamInfo{FieldOrder: "tt"}, true},
				{"bb", &core.StreamInfo{FieldOrder: "bb"}, true},
				{"tb", &core.StreamInfo{FieldOrder: "tb"}, true},
				{"bt", &core.StreamInfo{FieldOrder: "bt"}, true},
			} {
				t.Run(scan.name, func(t *testing.T) {
					f := RawFormat{Width: 1920, Height: 1080, FPSNum: 25, FPSDen: 1}
					if scan.interlaced {
						f.Width, f.Height, f.FPSNum = 1280, 720, 50
					}
					r := DecoderRequest{Live: true, InputURL: "http://127.0.0.1:8080/relay/stream", InputFormat: "mpegts", Format: f, InputVideo: scan.video}
					u, err := url.Parse(r.InputURL)
					if err != nil {
						t.Fatal(err)
					}
					m := (&Manager{}).setTestState(hardwareState{hw: hw, feat: feat})
					graph := liveHardwareGraph(hw, feat, r, tc.route)
					args := m.continuousDecoderArgs(r, u, graph, "tcp://127.0.0.1:19001", "tcp://127.0.0.1:19002")
					joined := strings.Join(args, " ")
					vf := args[slices.Index(args, "-vf")+1]
					for _, arg := range []string{tc.scale, tc.pad, "hwdownload,format=nv12", "fps=" + strconv.Itoa(f.FPSNum) + "/1,", "showinfo=checksum=0", "setpts=N*", "max(2,2*trunc("} {
						if !strings.Contains(vf, arg) {
							t.Errorf("filter graph missing %q: %s", arg, vf)
						}
					}
					if tc.route == AccelVAAPI && (!strings.Contains(vf, ":out_range=tv") || !strings.Contains(vf, "hwdownload,format=nv12,setsar=1,pad=") ||
						!strings.Contains(vf, ":(ow-iw)/2:(oh-ih)/2:color=black") || strings.Contains(vf, "pad_vaapi=")) {
						t.Errorf("VAAPI should pad with black after downloading: %s", vf)
					}
					if strings.Count(vf, "hwdownload") != 1 || strings.Contains(vf, tc.deinterlace) != scan.interlaced {
						t.Errorf("wrong field processing or transfers for interlaced=%t: %s", scan.interlaced, vf)
					}
					if tc.route == "cuda" && strings.Contains(vf, ":passthrough=0") {
						t.Errorf("CUDA scaler must allow matching frames to pass through: %s", vf)
					}
					for _, arg := range []string{"-hwaccel " + tc.route + " -hwaccel_output_format " + tc.surface, "-pix_fmt yuv420p -c:v rawvideo -threads:v 1 -fps_mode passthrough", "aresample=48000:async=1,asettb=1/48000,ashowinfo"} {
						if !strings.Contains(joined, arg) {
							t.Errorf("expected %q in %s", arg, joined)
						}
					}
					fallback := liveHardwareGraph(hw, features{}, r, tc.route)
					if len(fallback.input) != 0 || !strings.Contains(liveDecoderVideoFilter(f, fallback, nil), liveCPUDeinterlace+",scale=") {
						t.Fatalf("missing capabilities must select the original CPU decoder graph: %+v", fallback)
					}
				})
			}
		})
	}
}

func TestScheduledHEVCFieldsOnMac(t *testing.T) {
	m := (&Manager{}).setTestState(hardwareState{hw: core.HWAccel{Name: AccelVideoToolbox}, feat: testFeatures()})
	r := DecoderRequest{InputURL: "/media/film.mp4", Format: RawFormat{Width: 1920, Height: 1080, FPSNum: 50, FPSDen: 1}, InputVideo: &core.StreamInfo{Codec: "hevc", Width: 1920, Height: 1080, Interlaced: true}}
	u, _ := url.Parse(r.InputURL)
	args := func() []string {
		return m.continuousDecoderArgs(r, u, liveDecodeGraph{}, "tcp://127.0.0.1:19001", "tcp://127.0.0.1:19002")
	}
	mustContain(t, args(), "-hwaccel videotoolbox")
	mustNotContain(t, args(), hevcFieldFilter)
	r.InputVideo.HEVCFieldSequence = true
	mustNotContain(t, args(), "-hwaccel")
	mustContain(t, args(), hevcFieldFilter+",scale=")
}
