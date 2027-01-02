package transcode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type qsvToneMapMethod string

const (
	qsvToneMapNone         qsvToneMapMethod = ""
	qsvToneMapVPP          qsvToneMapMethod = "vpp"
	qsvToneMapOpenCL       qsvToneMapMethod = "opencl"
	qsvToneMapD3D11        qsvToneMapMethod = "d3d11"
	qsvToneMapOpenCLUpload qsvToneMapMethod = "opencl-upload"

	qsvToneMapAdmissionBudget = 3 * time.Second
	qsvToneMapProbeTimeout    = 8 * time.Second
	intelD3D11Device          = "d3d11va=dx:,vendor_id=0x8086"
)

type qsvToneMapper interface {
	method(hw core.HWAccel, f features, wait bool) qsvToneMapMethod
	status(hw core.HWAccel, f features) (available, known bool)
}

type qsvToneMapKey struct {
	peak    bool
	device  string
	encoder string
	vpp     bool
	opencl  bool
	d3d11   bool
	upload  bool
	height  int
}

// qsvToneMapGraph builds the QSV hardware HDR-to-SDR input and filter arguments
// shared by runtime playback and synthetic per-device validation.
func qsvToneMapGraph(peak bool, method qsvToneMapMethod, device string, w, h int) (input, filters []string, ok bool) {
	if w <= 0 || h <= 0 {
		return nil, nil, false
	}
	switch method {
	case qsvToneMapVPP:
		return []string{"-hwaccel", "qsv", "-hwaccel_output_format", "qsv"},
			[]string{fmt.Sprintf("vpp_qsv=w=%d:h=%d:format=nv12:tonemap=1", w, h)},
			true
	case qsvToneMapOpenCLUpload:
		// Older Intel drivers may expose OpenCL while lacking the hardware
		// interop needed for direct sharing. Resize before uploading P010 to
		// the Intel GPU; QSV consumes the downloaded, mapped NV12 frames.
		return []string{"-init_hw_device", "opencl=ocl:,device_type=gpu,device_vendor=Intel", "-filter_hw_device", "ocl"},
			[]string{fmt.Sprintf("scale=%d:%d", w, h), "format=p010le", "hwupload",
				openCLTone(peak, true),
				"hwdownload", "format=nv12"}, true
	case qsvToneMapD3D11:
		// Select Intel's D3D11 adapter even on a machine with a discrete GPU.
		// Download the mapped NV12 surfaces for QSV's system-memory input.
		return []string{"-init_hw_device", intelD3D11Device, "-hwaccel", "d3d11va",
				"-hwaccel_device", "dx", "-hwaccel_output_format", "d3d11"},
			[]string{amfScaleFilter("scale_d3d11", w, h, "p010le"),
				"tonemap_d3d11=tonemap=hable:format=nv12:t=bt709:m=bt709:p=bt709:r=tv",
				"hwdownload", "format=nv12"}, true
	case qsvToneMapOpenCL:
		dev := device
		if dev == "" {
			dev = DefaultVAAPIDevice
		}
		return []string{
				"-init_hw_device", "vaapi=va:" + dev,
				"-init_hw_device", "qsv=qs@va",
				"-init_hw_device", "opencl=ocl@va",
				"-filter_hw_device", "ocl",
				"-hwaccel", "qsv",
				"-hwaccel_output_format", "qsv",
			},
			[]string{
				fmt.Sprintf("vpp_qsv=w=%d:h=%d:format=p010le", w, h),
				"hwmap=derive_device=opencl",
				openCLTone(peak, true),
				"hwmap=derive_device=qsv:reverse=1:extra_hw_frames=16",
			},
			true
	default:
		return nil, nil, false
	}
}

func qsvCandidates(hw core.HWAccel, f features) (vpp, opencl bool, encoder string) {
	if hw.Name != AccelQSV || hw.NoGPUTonemap || !f.hwaccels["qsv"] || !f.hasFilter("vpp_qsv") {
		return false, false, ""
	}
	switch {
	case contains(hw.Encoders, "h264_qsv"):
		encoder = "h264_qsv"
	case contains(hw.Encoders, "hevc_qsv"):
		encoder = "hevc_qsv"
	default:
		return false, false, ""
	}
	vpp = f.vppQSVTonemap
	opencl = f.hwaccels["vaapi"] && f.hasFilter("hwmap") && f.listsOpenCLToneMap()
	return vpp, opencl, encoder
}

func qsvHardwareToneMapAvailable(f features, hw core.HWAccel) bool {
	if _, candidate := sourceQSVToneMapKey(hw, f); !candidate || f.qsvToneMap == nil {
		return false
	}
	avail, known := f.qsvToneMap.status(hw, f)
	return known && avail
}

func qsvToneMapPendingCandidate(f features, hw core.HWAccel) bool {
	if _, candidate := sourceQSVToneMapKey(hw, f); !candidate || f.qsvToneMap == nil {
		return false
	}
	_, known := f.qsvToneMap.status(hw, f)
	return !known
}

func qsvDeviceDriverFingerprint(device string) string {
	var parts []string
	if device != "" {
		devDir := filepath.Join(sysfsDRM, filepath.Base(device), "device")
		for _, field := range []string{"vendor", "device", "revision"} {
			if b, err := os.ReadFile(filepath.Join(devDir, field)); err == nil {
				if v := strings.TrimSpace(string(b)); v != "" {
					parts = append(parts, v)
				}
			}
		}
		if link, err := os.Readlink(filepath.Join(devDir, "driver")); err == nil {
			drv := filepath.Base(link)
			parts = append(parts, drv)
			if b, err := os.ReadFile(filepath.Join("/sys/module", drv, "srcversion")); err == nil {
				if v := strings.TrimSpace(string(b)); v != "" {
					parts = append(parts, v)
				}
			}
		}
	}
	if va := strings.TrimSpace(os.Getenv("LIBVA_DRIVER_NAME")); va != "" {
		parts = append(parts, "libva="+va)
	}
	return strings.Join(parts, ":")
}

func sourceQSVToneMapKey(hw core.HWAccel, f features) (qsvToneMapKey, bool) {
	vpp, opencl, enc := qsvCandidates(hw, f)
	windows := enc != "" && f.goos == "windows" && hw.Device == "" && f.hasFilter("hwdownload")
	d3d11 := windows && f.hwaccels["d3d11va"] && f.hasFilter("scale_d3d11") && f.hasFilter("tonemap_d3d11")
	upload := windows && f.hasFilter("scale") && f.hasFilter("hwupload") && f.listsOpenCLToneMap()
	if !vpp && !opencl && !d3d11 && !upload {
		return qsvToneMapKey{}, false
	}
	return qsvToneMapKey{
		peak:    f.openCLPeak,
		device:  hw.Device,
		encoder: enc,
		vpp:     vpp,
		opencl:  opencl,
		d3d11:   d3d11,
		upload:  upload,
	}, true
}

// QSV uses the same background worker and persisted verdicts as decoding.
type qsvToneMapCache struct {
	*decodeProbeCache
}

func (k qsvToneMapKey) capabilityKey() decodeKey {
	key := decodeKey{operation: "hdr-to-sdr", accel: AccelQSV, device: k.device,
		codec: k.encoder, variant: fmt.Sprintf("vpp=%t,opencl=%t,d3d11=%t,upload=%t", k.vpp, k.opencl, k.d3d11, k.upload)}
	if k.opencl || k.upload {
		key.variant += openCLToneVariant(k.peak)
	}
	if k.vpp && len(k.candidates()) > 1 {
		key.variant += ",vpp last" // earlier versions tried it first, and stopped there
	}
	if k.height != 0 {
		key.variant += fmt.Sprintf(":%dp", k.height)
	}
	return key
}

func (c *qsvToneMapCache) status(hw core.HWAccel, f features) (bool, bool) {
	k, ok := sourceQSVToneMapKey(hw, f)
	if !ok {
		return false, true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	legacy := k.capabilityKey()
	if c.nonblocking {
		k.height = 1080
		if supported, known := c.results[k.capabilityKey()]; known {
			return supported, true
		}
	}
	prior, known := c.priorVerdictLocked(k.capabilityKey(), legacy)
	return c.results[prior], known
}

func (c *qsvToneMapCache) method(hw core.HWAccel, f features, wait bool) qsvToneMapMethod {
	return c.methodAt(hw, f, wait, 1080)
}

func qsvToneMethodAt(f features, hw core.HWAccel, wait bool, height int) qsvToneMapMethod {
	if sized, ok := f.qsvToneMap.(*qsvToneMapCache); ok {
		return sized.methodAt(hw, f, wait, height)
	}
	return f.qsvToneMap.method(hw, f, wait)
}

func (c *qsvToneMapCache) methodAt(hw core.HWAccel, f features, wait bool, height int) qsvToneMapMethod {
	k, ok := sourceQSVToneMapKey(hw, f)
	if ok && (k.opencl || k.upload) && !f.canOpenCLToneMap() {
		k, ok = sourceQSVToneMapKey(hw, f)
	}
	if !ok {
		return qsvToneMapNone
	}
	var budget time.Duration
	if wait {
		budget = qsvToneMapAdmissionBudget
	}
	legacy := k.capabilityKey()
	if c.nonblocking {
		k.height = capabilitySampleHeight(height)
	}
	supported, reason := c.requestWithLegacy(k.capabilityKey(), legacy, func(ctx context.Context) (bool, string) {
		method, reason := c.probe(ctx, k)
		return method != qsvToneMapNone, reason
	}, budget)
	switch {
	case supported:
		return qsvToneMapMethod(capabilityMethod(reason))
	case capabilityMethod(reason) == noToneMethod:
		return qsvToneMapNone
	}
	return k.unchecked()
}

// unchecked is the way to take while nothing is known about this card: the first
// one that ends with an error where it can't convert. vpp_qsv says nothing where the
// driver is too old for it, and the picture stays HDR. So a check has to have seen
// its colours; until then the processor does this one step.
func (k qsvToneMapKey) unchecked() qsvToneMapMethod {
	for _, method := range k.candidates() {
		if method != qsvToneMapVPP {
			return method
		}
	}
	return qsvToneMapNone
}

// candidates are the ways to try, the best one first. A key has at least one.
// vpp_qsv comes last: a film without mastering data and light level goes through it
// unchanged and without an error, also where a check has seen it convert its sample.
func (k qsvToneMapKey) candidates() []qsvToneMapMethod {
	var candidates []qsvToneMapMethod
	if k.opencl {
		candidates = append(candidates, qsvToneMapOpenCL)
	}
	if k.upload {
		candidates = append(candidates, qsvToneMapOpenCLUpload)
	}
	if k.d3d11 {
		candidates = append(candidates, qsvToneMapD3D11)
	}
	if k.vpp {
		candidates = append(candidates, qsvToneMapVPP)
	}
	return candidates
}

func (c *qsvToneMapCache) probe(ctx context.Context, k qsvToneMapKey) (qsvToneMapMethod, string) {
	sampleEnc := ""
	switch {
	case c.encoders["libx265"]:
		sampleEnc = "libx265"
	case c.encoders["hevc_qsv"]:
		sampleEnc = "hevc_qsv"
	default:
		return qsvToneMapNone, "missing HEVC Main10 encoder for synthetic HDR sample"
	}

	dir, err := os.MkdirTemp(c.dir, "qsv-tonemap-probe-")
	if err != nil {
		return qsvToneMapNone, "cannot create tone-map probe directory"
	}
	defer os.RemoveAll(dir)

	// Each step has its own limit: on a slow or busy card the first ones would
	// otherwise leave no time for the last.
	unfinished := false
	runFFmpeg := func(args []string) (string, bool) {
		ctx, cancel := context.WithTimeout(ctx, hardwareTestLimit(ctx, qsvToneMapProbeTimeout))
		defer cancel()
		var stderr bytes.Buffer
		err := c.runner.Run(ctx, Command{
			Path:       c.ffmpeg,
			Args:       append([]string{"-hide_banner", "-nostdin", "-loglevel", "error", "-xerror", "-abort_on", "empty_output", "-threads", "1", "-filter_threads", "1"}, args...),
			Stderr:     &stderr,
			Background: true, hardwareProbe: true,
		})
		detail := strings.TrimSpace(stderr.String())
		if len(detail) > 400 {
			detail = detail[len(detail)-400:]
		}
		if err != nil {
			unfinished = unfinished || ctx.Err() != nil || passingTrouble(detail)
			if detail == "" {
				detail = err.Error()
			}
			return detail, false
		}
		return "", true
	}

	sample := filepath.Join(dir, "sample-hdr10.mkv")
	width, height, rate := 160, 90, 4
	if k.height != 0 {
		width, height = k.height*16/9, k.height
		rate = 2
	}
	srcFilter := fmt.Sprintf("color=c=gray:size=%dx%d:rate=%d:duration=1,format=yuv420p10le,setparams=range=tv:color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc", width, height, rate)
	sampleArgs := []string{"-f", "lavfi", "-i", srcFilter, "-an"}
	if sampleEnc == "libx265" {
		sampleArgs = append(sampleArgs,
			"-c:v", "libx265",
			"-preset", "ultrafast",
			"-pix_fmt", "yuv420p10le",
			"-profile:v", "main10",
			"-color_primaries", "bt2020",
			"-color_trc", "smpte2084",
			"-colorspace", "bt2020nc",
			"-x265-params", "pools=none:frame-threads=1:log-level=error:hdr10=1:repeat-headers=1:colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc:master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,1):max-cll=1000,400",
		)
	} else {
		if k.device != "" {
			sampleArgs = append([]string{"-qsv_device", k.device}, sampleArgs...)
		}
		sampleArgs = append(sampleArgs,
			"-vf", "format=p010le",
			"-c:v", "hevc_qsv",
			"-profile:v", "main10",
			"-color_primaries", "bt2020",
			"-color_trc", "smpte2084",
			"-colorspace", "bt2020nc",
		)
	}
	sampleArgs = append(sampleArgs, "-y", sample)
	if detail, ok := runFFmpeg(sampleArgs); !ok {
		if unfinished {
			return qsvToneMapNone, unfinishedTone + ": " + detail
		}
		return qsvToneMapNone, "synthetic PQ sample encode failed: " + detail
	}

	var failures []string
	for _, candidate := range k.candidates() {
		input, filters, ok := qsvToneMapGraph(k.peak, candidate, k.device, width, height)
		if !ok {
			continue
		}
		outPath := filepath.Join(dir, "out-"+string(candidate)+".mkv")
		var args []string
		if k.device != "" && !contains(input, "-init_hw_device") {
			args = append(args, "-qsv_device", k.device)
		}
		args = append(args, input...)
		args = append(args,
			"-i", sample,
			"-an",
			"-filter_complex", "[0:0]"+strings.Join(filters, ",")+"[vout]",
			"-map", "[vout]",
			"-c:v", k.encoder,
		)
		if k.encoder == "h264_qsv" {
			args = append(args, "-profile:v", "high")
		}
		args = append(args, "-y", outPath)

		if detail, runOK := runFFmpeg(args); !runOK {
			failures = append(failures, string(candidate)+": "+detail)
			continue
		}
		reason, valid := c.verifySDROutput(ctx, outPath)
		if !valid {
			failures = append(failures, string(candidate)+": "+reason)
			continue
		}
		note := string(candidate) + ": synthetic 10-bit PQ -> 8-bit SDR BT.709 probe passed"
		if len(failures) > 0 {
			note += " (after " + strings.Join(failures, "; ") + ")"
		}
		return candidate, note
	}
	if len(failures) == 0 {
		return qsvToneMapNone, "no QSV hardware tone-map filters in FFmpeg build"
	}
	said := strings.Join(failures, "; ")
	if unfinished || ctx.Err() != nil || passingTrouble(said) {
		return qsvToneMapNone, unfinishedTone + ": " + said
	}
	return qsvToneMapNone, noToneMethod + ": " + said
}

func (c *qsvToneMapCache) verifySDROutput(ctx context.Context, outPath string) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, hardwareTestLimit(ctx, qsvToneMapProbeTimeout))
	defer cancel()
	var stdout bytes.Buffer
	err := c.runner.Run(ctx, Command{
		Path:       c.ffprobe,
		Args:       []string{"-v", "error", "-select_streams", "v:0", "-show_entries", "stream=codec_name,pix_fmt,bits_per_raw_sample,color_range,color_space,color_transfer,color_primaries", "-of", "json", outPath},
		Stdout:     &stdout,
		Background: true, hardwareProbe: true,
	})
	if err != nil {
		return "output verification ffprobe failed", false
	}
	var probed struct {
		Streams []struct {
			Codec          string `json:"codec_name"`
			PixFmt         string `json:"pix_fmt"`
			BitsPerSample  string `json:"bits_per_raw_sample"`
			ColorRange     string `json:"color_range"`
			ColorSpace     string `json:"color_space"`
			ColorTransfer  string `json:"color_transfer"`
			ColorPrimaries string `json:"color_primaries"`
		} `json:"streams"`
	}
	if json.Unmarshal(stdout.Bytes(), &probed) != nil || len(probed.Streams) != 1 {
		return "output verification JSON invalid", false
	}
	st := probed.Streams[0]
	if st.PixFmt != "yuv420p" && st.PixFmt != "nv12" {
		return fmt.Sprintf("unexpected output pix_fmt %q (want 8-bit yuv420p/nv12)", st.PixFmt), false
	}
	if st.BitsPerSample != "" && st.BitsPerSample != "0" && st.BitsPerSample != "8" {
		return fmt.Sprintf("unexpected output bit depth %q (want 8)", st.BitsPerSample), false
	}
	if st.ColorRange != "tv" {
		return fmt.Sprintf("unexpected output range %q (want limited range)", st.ColorRange), false
	}
	if st.ColorTransfer != "bt709" || st.ColorPrimaries != "bt709" || st.ColorSpace != "bt709" {
		return fmt.Sprintf("unexpected output colour %s/%s/%s (want bt709/bt709/bt709)", st.ColorPrimaries, st.ColorTransfer, st.ColorSpace), false
	}
	return "", true
}
