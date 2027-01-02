package transcode

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const vaapiDeinterlace = "deinterlace_vaapi=rate=frame:mode=default"

func vaapiRateMode(s runSpec, enc string, tenBit bool) string {
	key := enc
	if enc == "hevc_vaapi" && tenBit {
		if !s.AdaptiveHLS {
			return vaapiMain10RC(s.Accel, s.Rate.Quality)
		}
		key = vaapiMain10
		if s.Accel.VAAPIBitrateRC[key] == "" {
			return "CQP" // No bitrate-controlled Main10 mode was qualified.
		}
	}
	bitrate := s.Accel.VAAPIBitrateRC[key]
	if bitrate == "" {
		bitrate = "VBR"
	}
	constrainedAVC := enc == "h264_vaapi" && s.Decision.StartupAVC && s.Decision.H264Level > 0
	if s.AdaptiveHLS || !s.Rate.Quality || constrainedAVC {
		return bitrate
	}
	quality := s.Accel.VAAPIQualityRC[key]
	if quality == "" {
		return "QVBR"
	}
	if quality == "CQP" && s.requiresHLSPeak() {
		return bitrate
	}
	return quality
}

// A driver can accept the VPP call and still leave the fields combed.
// Admit the filter only when it removes combing from a known interlaced
// moving picture, allowing idet's initial classification to settle.
func (d hwDetector) probeVAAPIDeinterlace(ctx context.Context, device string) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	const key = "lavfi.idet.multiple.current_frame"
	var stdout bytes.Buffer
	err := d.runner.Run(ctx, Command{Path: d.ffmpeg, Stdout: &stdout, Args: []string{
		"-hide_banner", "-nostdin", "-loglevel", "error", "-xerror", "-vaapi_device", device,
		"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=60,tinterlace=mode=interleave_top,format=nv12",
		"-vf", "hwupload," + vaapiDeinterlace + ",hwdownload,format=nv12,idet,metadata=mode=print:key=" + key + ":file=-",
		"-frames:v", "32", "-f", "null", "-",
	}})
	if err != nil {
		return false
	}
	frames, progressive := strings.Count(stdout.String(), key), strings.Count(stdout.String(), key+"=progressive")
	return frames > 0 && progressive*4 >= frames*3
}

// noToneMethod begins the result of a check in which every way to take the HDR
// out failed on this card.
const noToneMethod = "no way on this card"

// unfinishedTone begins the result of a check that ran out of time or found the card
// in use. It says nothing about the card and is made again when nobody watches.
const unfinishedTone = "the check did not come to an end"

type vaapiToneMethod string

const (
	vaapiToneVPP          vaapiToneMethod = "vaapi"
	vaapiToneOpenCL       vaapiToneMethod = "opencl"
	vaapiToneVulkan       vaapiToneMethod = "vulkan"
	vaapiToneVulkanVPP    vaapiToneMethod = "vulkan-vpp"
	vaapiToneVulkanDirect vaapiToneMethod = "vulkan-direct"
)

type vaapiToneKey struct {
	source, encoder string
	tenBit, full    bool
	probeHeight     int
}

func (m vaapiToneMethod) usesVulkan() bool {
	return m == vaapiToneVulkan || m == vaapiToneVulkanVPP || m == vaapiToneVulkanDirect
}

// FFmpeg names the first VAAPI device opened with -vaapi_device vaapi0.
const (
	vaapiDeviceName   = "vaapi0"
	vaapiVulkanDevice = "vulkan=vk@" + vaapiDeviceName
	vaapiOpenCLDevice = "opencl=ocl@" + vaapiDeviceName
	vaapiVulkanImport = "hwmap=derive_device=vulkan:mode=read+direct"
)

// Main and private encoders can open the same render node. Share device-loss
// state across them for the lifetime of the Ether process.
var vaapiVulkanDevices sync.Map // canonical render node -> *vaapiVulkanState

type vaapiVulkanState struct {
	device string
	log    *slog.Logger
	lost   atomic.Bool
}

func vaapiVulkanStateFor(hw core.HWAccel, log *slog.Logger) *vaapiVulkanState {
	device := vaapiDevice(hw)
	if canonical, err := filepath.EvalSymlinks(device); err == nil {
		device = canonical
	}
	state, _ := vaapiVulkanDevices.LoadOrStore(device, &vaapiVulkanState{device: device, log: log})
	return state.(*vaapiVulkanState)
}

func (s *vaapiVulkanState) unavailable() bool {
	return false // the next stream opens a device of its own
}

func vaapiVulkanDeviceLost(line string) bool {
	line = strings.ToLower(line)
	return strings.Contains(line, "vk_error_device_lost") ||
		(strings.Contains(line, "radv/amdgpu:") && strings.Contains(line, "context is lost"))
}

func (s *vaapiVulkanState) watch(args []string, stderr io.Writer) io.Writer {
	if s == nil || !slices.Contains(args, vaapiVulkanDevice) {
		return stderr
	}
	return io.MultiWriter(stderr, &lineWriter{fn: func(line string) {
		if vaapiVulkanDeviceLost(line) && s.lost.CompareAndSwap(false, true) {
			s.log.Warn("VAAPI Vulkan tone mapping lost its device; this stream goes on without it", "device", s.device)
		}
	}})
}

func vaapiScale(w, h int, pixel string) string {
	return fmt.Sprintf("scale_vaapi=w=%d:h=%d:format=%s", w, h, pixel)
}

func vaapiToneScaleDownload(w, h int) []string {
	return []string{vaapiScale(w, h, "p010le"), "hwdownload", "format=p010le"}
}

// Main10 has no implicit rate-control default. Either preference can use
// the other probe result when its own result is missing.
func vaapiMain10RC(hw core.HWAccel, quality bool) string {
	preferred, alternate := hw.VAAPIBitrateRC[vaapiMain10], hw.VAAPIQualityRC[vaapiMain10]
	if quality {
		preferred, alternate = alternate, preferred
	}
	if preferred != "" {
		return preferred
	}
	return alternate
}

func vaapiDevice(hw core.HWAccel) string {
	if hw.Device != "" {
		return hw.Device
	}
	return DefaultVAAPIDevice
}

// Choose the output before delivery publishes its codec and dynamic range.
func (m *Manager) vaapiHDRFallback(st *hardwareState, info core.MediaInfo, caps core.ClientCaps, opts core.DecideOptions, pol Policy, hdr core.Decision) (core.Decision, bool) {
	v := info.Video()
	if st.hw.Name != AccelVAAPI || caps.Download || hdr.Kind != core.DecisionTranscode || !hdr.EncodesVideo(info) ||
		hdr.ToneMap || hdr.VideoCodec != "hevc" || v == nil || !keepsHDR(v) {
		return core.Decision{}, false
	}
	devices := st.devices()
	for _, device := range devices {
		spec := runSpec{Info: info, Decision: hdr, Accel: device.hw, Features: device.feat}
		if _, hardware := spec.videoEncoder(); hardware {
			return core.Decision{}, false
		}
	}
	for _, codec := range []string{"hevc", "h264"} {
		if len(caps.VideoCodecs) != 0 && !caps.SupportsVideo(codec) {
			continue
		}
		sdr := decide(info, caps, opts, pol, codec)
		for _, device := range devices {
			if device.hw.Name != AccelVAAPI {
				continue
			}
			spec := runSpec{Info: info, Decision: sdr, Accel: device.hw, Features: device.feat}
			if !sdr.ToneMap || !spec.usesHW() {
				continue
			}
			m.guardDecode(&spec, "")
			amdTone := device.feat.hasFilter("tonemapx") && device.feat.drmGraphics(device.hw).Vendor == "amd"
			if !amdTone && spec.vaapiToneMethod(v, planPicture(spec, v, codec)) == "" {
				continue
			}
			plan := planVideo(spec, v)
			// The card can encode SDR even when the processor maps HDR.
			if plan.err == nil && (hardwareToneGraph(plan) || amdTone && strings.Contains(plan.graph, "tonemapx=")) {
				return sdr, true
			}
		}
	}
	return core.Decision{}, false
}

func (s runSpec) vaapiToneMethod(v *core.StreamInfo, pic picturePlan) vaapiToneMethod {
	if s.Features.vaapiToneMap == nil || s.Accel.NoGPUTonemap || s.Features.softwareToneMapOnly {
		return ""
	}
	codec := s.Decision.VideoCodec
	if codec == "" {
		codec = "h264"
	}
	key := vaapiToneKey{source: encodedRange(v), encoder: codec + "_vaapi", tenBit: pic.tenBit, full: pictureOf(v).full}
	if cache, ok := s.Features.decode.(*decodeProbeCache); ok && cache.nonblocking && v != nil {
		key.probeHeight = max(v.Height, v.Width*9/16)
	}
	method := s.Features.vaapiToneMap(key)
	// Both copied Vulkan graphs move the picture through host memory
	// twice. On Radeon, use the existing scale-before-tonemapx path
	// instead. Native VPP and mapped OpenCL never make that round trip.
	if (method == vaapiToneVulkan || method == vaapiToneVulkanVPP) && !pic.tenBit && s.Features.hasFilter("tonemapx") && s.Features.drmGraphics(s.Accel).Vendor == "amd" {
		return ""
	}
	return method
}

func vaapiVulkanDirectCandidate(f features, hw core.HWAccel) bool {
	// The Radeon copy path avoids importing radeonsi DRM modifiers into RADV
	// and mapping Vulkan output back into VAAPI, which can reset the AMD
	// compute ring. Require a positively identified Intel render node before
	// attempting the direct interop probe.
	return !hw.NoGPUScale && f.hwaccels["vulkan"] && f.hasFilter("libplacebo") &&
		f.hasFilter("hwmap") && f.hasFilter("scale_vaapi") && f.drmGraphics(hw).Vendor == "intel"
}

func vaapiToneGraph(peak bool, method vaapiToneMethod, device string, w, h int, decode, tenBit, softwareOut bool) (input, chain []string, upload string) {
	if method == vaapiToneVulkanDirect && (!decode || softwareOut) {
		// Preserve the copied graph for software decode and filters that need
		// a software canvas, including the first retry after decoder failure.
		method = vaapiToneVulkanVPP
	}
	pixel := "nv12"
	if tenBit {
		pixel = "p010le"
	}
	input = []string{"-vaapi_device", device}
	upload = "hwupload"
	switch method {
	case vaapiToneVulkan, vaapiToneVulkanVPP, vaapiToneVulkanDirect:
		input = append(input, "-init_hw_device", vaapiVulkanDevice, "-filter_hw_device", "vk")
		upload = "hwupload=derive_device=vaapi"
	case vaapiToneOpenCL:
		input = append(input, "-init_hw_device", vaapiOpenCLDevice, "-filter_hw_device", vaapiDeviceName)
	default:
		input = append(input, "-filter_hw_device", vaapiDeviceName)
	}
	if decode {
		input = append(input, "-hwaccel", "vaapi", "-hwaccel_device", vaapiDeviceName, "-hwaccel_output_format", "vaapi")
	} else if method != vaapiToneVulkan {
		chain = append(chain, "format=p010le", upload)
	}
	switch method {
	case vaapiToneVulkanDirect:
		chain = append(chain,
			vaapiVulkanImport, "format=vulkan",
			"libplacebo=format="+pixel+":tonemapping=hable:color_primaries=bt709:color_trc=bt709:colorspace=bt709:range=tv",
			"hwmap=derive_device=vaapi:mode=read+direct", "format=vaapi", vaapiScale(w, h, pixel))
	case vaapiToneVPP:
		chain = append(chain, vaapiScale(w, h, "p010le"), "tonemap_vaapi=format="+pixel+":t=bt709:m=bt709:p=bt709")
	case vaapiToneOpenCL:
		chain = append(chain, vaapiScale(w, h, "p010le"), "hwmap=derive_device=opencl",
			openCLTone(peak, true),
			"hwmap=derive_device=vaapi:reverse=1:extra_hw_frames=16", "format=vaapi")
	case vaapiToneVulkan, vaapiToneVulkanVPP:
		if method == vaapiToneVulkanVPP {
			chain = append(chain, vaapiScale(w, h, "p010le"))
		}
		if decode || method == vaapiToneVulkanVPP {
			chain = append(chain, "hwdownload", "format=p010le")
		}
		chain = append(chain, fmt.Sprintf("libplacebo=w=%d:h=%d:format=%s:tonemapping=hable:color_primaries=bt709:color_trc=bt709:colorspace=bt709:range=tv", w, h, pixel), "format="+pixel)
		if !softwareOut {
			chain = append(chain, upload)
		}
		return input, chain, upload
	}
	if softwareOut {
		chain = append(chain, "hwdownload", "format="+pixel)
	}
	return input, chain, upload
}

// Register a fixed set of demand-only probes for this manager's device and
// FFmpeg build. Concurrent sessions requesting the same conversion share it.
func newVAAPIToneMapper(cache *decodeProbeCache, d hwDetector, f features, hw core.HWAccel, ffprobe, dir string) func(vaapiToneKey) vaapiToneMethod {
	keys := map[vaapiToneKey]bool{}
	if hw.Name == AccelVAAPI && !hw.NoGPUTonemap && f.hwaccels["vaapi"] {
		for _, source := range []string{rangeHDR10, rangeHLG} {
			for _, encoder := range hw.Encoders {
				for _, tenBit := range []bool{false, true} {
					if tenBit && (encoder != "hevc_vaapi" || vaapiMain10RC(hw, false) == "") {
						continue
					}
					for _, full := range []bool{false, true} {
						key := vaapiToneKey{source: source, encoder: encoder, tenBit: tenBit, full: full}
						if len(vaapiToneCandidates(f, hw, key)) > 0 {
							keys[key] = true
						}
					}
				}
			}
		}
	}
	if len(keys) == 0 {
		return nil
	}
	return func(key vaapiToneKey) vaapiToneMethod {
		shape := key.probeHeight
		key.probeHeight = 0
		if !keys[key] {
			return ""
		}
		candidates := vaapiToneCandidates(f, hw, key)
		if slices.Contains(candidates, vaapiToneOpenCL) && !f.canOpenCLToneMap() {
			candidates = vaapiToneCandidates(f, hw, key)
		}
		if len(candidates) == 0 {
			return ""
		}
		variant := vaapiToneVariant(f, hw, key, candidates)
		legacy := decodeKey{operation: "hdr-to-sdr", accel: AccelVAAPI, device: vaapiDevice(hw),
			codec: key.encoder, profile: key.source, variant: variant}
		capKey := legacy
		if cache.nonblocking {
			key.probeHeight = capabilitySampleHeight(shape)
			capKey.variant += fmt.Sprintf(":%dp", key.probeHeight)
		}
		// Which way this card takes is not known yet. Try the likely one: a
		// stream whose card refuses it gets this one step from the processor.
		// Each of them ends with an error where it can't convert: tonemap_vaapi
		// asks the driver first (see qsvToneMapKey.unchecked for one that doesn't).
		likely := candidates[0]
		if i := slices.IndexFunc(candidates, func(m vaapiToneMethod) bool { return m != vaapiToneVPP }); i > 0 && f.drmGraphics(hw).Vendor == "amd" {
			likely = candidates[i] // Mesa has no HDR in its video processing
		}
		if !f.hasEncoder("libx265") {
			return likely // no sample to check it with
		}
		ok, reason := cache.requestWithLegacy(capKey, legacy, func(ctx context.Context) (bool, string) {
			method, why := probeVAAPIToneMap(ctx, d, f, hw, ffprobe, dir, key, candidates)
			if method == "" {
				return false, why
			}
			return true, string(method) + ": synthetic HDR to SDR BT.709 probe passed"
		}, 3*time.Second)
		if ok {
			return vaapiToneMethod(capabilityMethod(reason))
		}
		if capabilityMethod(reason) == noToneMethod {
			return ""
		}
		return likely
	}
}

func vaapiToneVariant(f features, hw core.HWAccel, key vaapiToneKey, candidates []vaapiToneMethod) string {
	variant := fmt.Sprintf("%t:%t:%v", key.tenBit, key.full, candidates)
	if slices.Contains(candidates, vaapiToneOpenCL) {
		variant += openCLToneVariant(f.openCLPeak)
	}
	if f.drmGraphics(hw).main10Unsafe() {
		variant += ":software-upload"
	}
	return variant
}

func vaapiToneCandidates(f features, hw core.HWAccel, key vaapiToneKey) []vaapiToneMethod {
	var candidates []vaapiToneMethod
	if !key.full && key.source == rangeHDR10 && !hw.NoGPUScale && f.hasFilter("tonemap_vaapi") {
		candidates = append(candidates, vaapiToneVPP)
	}
	if !key.full && !key.tenBit && !hw.NoGPUScale && f.hasFilter("hwmap") && f.listsOpenCLToneMap() {
		candidates = append(candidates, vaapiToneOpenCL)
	}
	if f.hwaccels["vulkan"] && f.hasFilter("libplacebo") && f.hasFilter("hwdownload") && f.hasFilter("hwupload") {
		if !hw.NoGPUScale {
			if vaapiVulkanDirectCandidate(f, hw) {
				candidates = append(candidates, vaapiToneVulkanDirect)
			}
			candidates = append(candidates, vaapiToneVulkanVPP)
		}
		candidates = append(candidates, vaapiToneVulkan)
	}
	return candidates
}

func probeVAAPIToneMap(ctx context.Context, d hwDetector, f features, hw core.HWAccel, ffprobe, dir string, key vaapiToneKey, candidates []vaapiToneMethod) (vaapiToneMethod, string) {
	if d.vaapiVulkan.unavailable() && !slices.ContainsFunc(candidates, func(method vaapiToneMethod) bool {
		return !method.usesVulkan()
	}) {
		return "", "no Vulkan device for the check"
	}
	tmp, err := os.MkdirTemp(dir, "vaapi-tonemap-")
	if err != nil {
		return "", "no folder for the check"
	}
	defer os.RemoveAll(tmp)
	sample, out := filepath.Join(tmp, "hdr.mkv"), filepath.Join(tmp, "sdr.mkv")
	inputW, inputH, outputW, outputH, fps := 320, 240, 160, 120, 30.0
	if key.probeHeight != 0 {
		inputW, inputH = key.probeHeight*16/9, key.probeHeight
		outputW, outputH, fps = inputW, inputH, 2
	}
	src := vaapiHDRSample(key, inputW, inputH, 1, fps)
	prefix := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-xerror", "-abort_on", "empty_output"}
	args := append(append([]string{}, prefix...), "-f", "lavfi", "-i", src, "-c:v", "libx265", "-preset", "ultrafast",
		"-x265-params", "pools=none:frame-threads=1:log-level=error"+vaapiHDRMetadata(key.source), sample)
	if err := d.testRun(ctx, args); err != nil {
		d.log.Debug("VAAPI HDR probe sample failed", "err", err)
		return "", "no sample for the check"
	}
	codec := strings.TrimSuffix(key.encoder, "_vaapi")
	spec := runSpec{Accel: hw, Rate: rateControl{TargetKbps: 1000}}
	pic := picturePlan{w: outputW, h: outputH, tenBit: key.tenBit}
	encode := planEncodeArgs(spec, pic, key.encoder, codec, true)
	wantPixel := "yuv420p"
	if key.tenBit {
		wantPixel = "yuv420p10le"
	}
	inconclusive := false
	for _, method := range candidates {
		if method.usesVulkan() && d.vaapiVulkan.unavailable() {
			continue
		}
		// Qualify the upload path used when the AMD Main10 decode guard
		// requires software decoding for the actual source.
		decode := !amdVAAPIMain10Unsafe(vaapiDevice(hw))
		input, chain, _ := vaapiToneGraph(f.openCLPeak, method, vaapiDevice(hw), pic.w, pic.h, decode, key.tenBit, false)
		args = append(append([]string{}, prefix...), input...)
		args = append(args, "-i", sample, "-vf", strings.Join(chain, ","), "-an")
		args = append(args, encode...)
		args = append(args, "-y", out)
		if err := d.testRun(ctx, args); err != nil {
			inconclusive = inconclusive || ctx.Err() != nil || passingTrouble(err.Error())
			d.log.Debug("VAAPI HDR probe failed", "device", hw.Device, "method", method, "err", err)
			continue
		}
		var stdout bytes.Buffer
		look, cancel := context.WithTimeout(ctx, hardwareTestLimit(ctx, 8*time.Second))
		err := d.runner.Run(look, Command{Path: ffprobe, Args: []string{"-v", "error", "-select_streams", "v:0",
			"-show_entries", "stream=pix_fmt,color_range,color_space,color_transfer,color_primaries", "-of", "csv=p=0", out}, Stdout: &stdout})
		inconclusive = inconclusive || look.Err() != nil
		cancel()
		if err == nil && strings.HasPrefix(strings.TrimSpace(stdout.String())+",", wantPixel+",tv,bt709,bt709,bt709,") {
			d.log.Debug("VAAPI HDR probe passed", "device", hw.Device, "method", method, "source", key.source, "encoder", key.encoder, "tenBit", key.tenBit)
			return method, ""
		}
	}
	if inconclusive || ctx.Err() != nil {
		return "", unfinishedTone
	}
	return "", noToneMethod + ": synthetic HDR to SDR encode or BT.709 output validation failed"
}

func vaapiHDRSample(key vaapiToneKey, w, h, seconds int, fps float64) string {
	transfer, rng := "smpte2084", "tv"
	if key.source == rangeHLG {
		transfer = "arib-std-b67"
	}
	if key.full {
		rng = "pc"
	}
	return fmt.Sprintf("testsrc2=size=%dx%d:rate=%g:duration=%d,format=yuv420p10le,setparams=range=%s:color_primaries=bt2020:colorspace=bt2020nc:color_trc=%s", w, h, fps, seconds, rng, transfer)
}

func vaapiHDRMetadata(source string) string {
	if source == rangeHLG {
		return ""
	}
	return ":hdr10=1:master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,50):max-cll=1000,400"
}

// processorHDRLimit uses the existing software thread budget only for
// routes doing substantial HDR work on the host. Recent progress on the
// same conversion route takes precedence. Never run a trial at Play.
func (m *Manager) processorHDRLimit(hw *hardwareState, info core.MediaInfo, d core.Decision) int {
	v := info.Video()
	if v == nil || !d.ToneMap || !d.EncodesVideo(info) || enhancementSelected(d) {
		return 0
	}
	switch hw.hw.Name {
	case AccelNone, AccelQSV:
	case AccelVAAPI:
		if hw.feat.drmGraphics(hw.hw).Vendor != "amd" {
			return 0
		}
	default:
		return 0
	}
	spec := runSpec{Info: info, Decision: d, Accel: hw.hw, Features: hw.feat}
	m.guardDecode(&spec, "")
	plan := planVideo(spec, v)
	if plan.err != nil {
		return 0
	}
	switch hw.hw.Name {
	case AccelQSV:
		// UHD software decode and scale before upload on older Intel.
		if hasHardwareDecode(plan.inputArgs) || !strings.Contains(plan.graph, "tonemap_opencl=") && !strings.Contains(plan.graph, "tonemapx=") {
			return 0
		}
	case AccelVAAPI:
		if hardwareToneGraph(plan) || !strings.Contains(plan.graph, "tonemapx=") {
			return 0
		}
	}
	threads := runtime.GOMAXPROCS(0)
	limit := 0
	for {
		w, h := decisionOutputSize(v, spec.Decision)
		speed := m.measuredEncodeSpeed(spec, continuationCommand(spec))
		need := softwareThreadBudget(w, h, math.MaxInt)
		if hw.hw.Name == AccelNone && int64(v.Width)*int64(v.Height) > 1920*1080 {
			// Estimate extra software HDR work from one machine, with more headroom above HD.
			if int64(w)*int64(h) > 1920*1080 {
				need *= 2
			} else {
				need += need / 2
			}
		}
		if speed >= ladderWithdrawalSpeed || speed == 0 && (h <= 720 || threads >= need) {
			return limit
		}
		// Check every lower rung for evidence before applying the
		// thread estimate, including an already successful 1440p.
		next := nextEncodeHeight(h)
		if next == 0 || limit > 0 && next >= limit {
			return limit
		}
		limit = next
		spec = lowerEncodeSpec(spec, next, lowerQualityForSpeed)
	}
}
