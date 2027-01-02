package transcode

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestHEVCFieldSequence(t *testing.T) {
	// Lab SPS only. The container claims progressive, the VUI signals fields.
	sps, err := hex.DecodeString("42010101600000030040000003000003007ba003c080221f7965654a4c2f0168680000030008000003032040")
	if err != nil {
		t.Fatal(err)
	}
	annex := append([]byte{0, 0, 0, 1}, sps...)
	hvcc := hevcProbeConfig(nil, hevcParameterNALs(annex, 0))
	for _, extra := range [][]byte{annex, hvcc} {
		v, ok := mapStream(ffprobeStream{CodecName: "hevc", CodecType: "video", Width: 1920, Height: 540, CodedHeight: 540, FieldOrder: "progressive", Extradata: fmt.Sprintf("00000000: %x", extra)})
		if !ok || !v.HEVCFieldSequence || !v.Interlaced || v.Height != 1080 || v.CodedHeight != 540 || v.FieldOrder == "progressive" {
			t.Fatalf("field probe: %+v", v)
		}
	}
	v := core.StreamInfo{Type: "video", Width: 1920, Height: 540}
	if err := videoConfig(&v, "hevc", hvcc, 0, nil); err != nil || !v.HEVCFieldSequence || v.Height != 1080 {
		t.Fatalf("native probe %v: %+v", err, v)
	}
	info := core.MediaInfo{Container: "mp4", Streams: []core.StreamInfo{v}}
	caps := core.ClientCaps{VideoCodecs: []string{"hevc", "h264"}, Containers: []string{"mp4"}}
	d := Decide(info, caps, allow(), Policy{})
	if !d.EncodesVideo(info) {
		t.Fatalf("copied fields: %+v", d)
	}
	info.Video().HEVCFieldSequence = false
	if frame := Decide(info, caps, allow(), Policy{}); !frame.VideoCopy {
		t.Fatalf("converted frame pictures: %+v", frame)
	}
	info.Video().HEVCFieldSequence = true
	for _, accel := range []string{AccelNone, AccelNVENC, AccelVAAPI, AccelVideoToolbox, AccelQSV, AccelAMF} {
		s := baseSpec(info, d)
		s.Accel = core.HWAccel{Name: accel, Encoders: []string{"h264_" + accel}, QSVDeinterlace: true, VAAPIDeinterlace: true, AMFDeinterlace: "yadif_cuda"}
		for _, f := range []string{"scale_cuda", "scale_vt", "scale_vaapi", "vpp_qsv"} {
			s.Features.filters[f] = true
		}
		args := buildArgs(s)
		mustContain(t, args, hevcFieldFilter)
		mustNotContain(t, args, "-hwaccel ", "yadif=", "deinterlace_vaapi", "vpp_qsv=")
		if route, _ := liveDecodeAdmission(&hardwareState{hw: s.Accel, feat: s.Features}, &v); route != "" {
			t.Fatalf("fields sent to %s", route)
		}
	}
	f := RawFormat{Width: 1920, Height: 1080, FPSNum: 50, FPSDen: 1}
	if !strings.HasPrefix(liveDecoderVideoFilter(f, liveDecodeGraph{}, &v), hevcFieldFilter+",scale=") {
		t.Fatal("live resize before field reconstruction")
	}
}

func TestHEVCFieldRows(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg unavailable")
	}
	// Each picture begins at a different time. Check every original line
	// survives at its own parity, including the last, unpaired picture.
	const w, h, n = 64, 32, 5
	src := make([]byte, w*h*n)
	for i := range src {
		src[i] = byte((i / w) * 7)
	}
	for parity, order := range []string{"tff", "bff"} {
		cmd := exec.Command("ffmpeg", "-v", "error", "-f", "rawvideo", "-pix_fmt", "gray", "-s", "64x32", "-r", "50", "-i", "-", "-vf", "setfield="+order+","+hevcFieldFilter, "-pix_fmt", "gray", "-f", "rawvideo", "-")
		cmd.Stdin = bytes.NewReader(src)
		got, err := cmd.CombinedOutput()
		if err != nil || len(got) != 2*len(src) {
			t.Fatalf("%s: %v, %d bytes", order, err, len(got))
		}
		for i := 0; i < h*n; i++ {
			start := (i*2 + parity) * w
			if !bytes.Equal(got[start:start+w], src[i*w:(i+1)*w]) {
				t.Fatalf("%s: lost source row %d", order, i)
			}
		}
	}
}

func TestHEVCFieldReplacement(t *testing.T) {
	original, _ := yellowstone()
	replacement := original
	replacement.Streams = append([]core.StreamInfo(nil), original.Streams...)
	replacement.Video().HEVCFieldSequence = true
	replacement.Video().Interlaced = true
	c, _ := contractOf(original, copyMKV())
	for _, contract := range []*videoContract{nil, c} {
		if d := adaptToContract(copyMKV(), original, replacement, ContainerMatroska, contract); !d.EncodesVideo(replacement) {
			t.Fatalf("copied fields on failover: %+v", d)
		}
	}
}
