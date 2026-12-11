package transcode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const liveCPUDeinterlace = "bwdif=mode=send_field:deint=interlaced"

// LiveDecodeState belongs to one granted source. A hardware failure sticks
// across decoder splices on that grant, so recovery can't keep retrying the
// graph that just failed. A different source gets its own state.
type LiveDecodeState struct {
	fallback atomic.Pointer[string]
}

// FallbackReason is empty until hardware ingest has to switch to the CPU.
func (s *LiveDecodeState) FallbackReason() string {
	if reason := s.fallback.Load(); reason != nil {
		return *reason
	}
	return ""
}

func (m *Manager) liveDecodeFallback(r DecoderRequest, reason string) {
	if r.LiveDecode.fallback.CompareAndSwap(nil, &reason) && m.log != nil {
		m.log.Warn("Live TV switched video input to the CPU", "session", r.SessionID, "hardware", m.hardware().hw.Name, "reason", reason)
	}
}

type liveDecodeGraph struct {
	input                            []string
	filters                          []string
	cpuDeinterlace, cpuScale, gpuPad bool
}

func liveFit(f RawFormat) (string, string) {
	return fmt.Sprintf("'if(gte(dar,%[1]d/%[2]d),%[1]d,max(2,2*trunc(%[2]d*dar/2)))'", f.Width, f.Height),
		fmt.Sprintf("'if(gte(dar,%[1]d/%[2]d),max(2,2*trunc(%[1]d/dar/2)),%[2]d)'", f.Width, f.Height)
}

func liveDecoderVideoFilter(f RawFormat, hw liveDecodeGraph) string {
	chain := append([]string(nil), hw.filters...)
	if len(hw.input) == 0 || hw.cpuDeinterlace {
		chain = append(chain, liveCPUDeinterlace)
	}
	if len(hw.input) == 0 || hw.cpuScale {
		w, h := liveFit(f)
		chain = append(chain, "scale=w="+w+":h="+h)
	}
	chain = append(chain, "setsar=1")
	if !hw.gpuPad {
		chain = append(chain, livePad("pad", f))
	}
	return strings.Join(append(chain, fmt.Sprintf("fps=%d/%d", f.FPSNum, f.FPSDen)), ",")
}

func livePad(name string, f RawFormat) string {
	return fmt.Sprintf("%s=%d:%d:(ow-iw)/2:(oh-ih)/2", name, f.Width, f.Height)
}

func liveHardwareGraph(hw core.HWAccel, feat features, r DecoderRequest, route string) liveDecodeGraph {
	f, v := r.Format, r.InputVideo
	// A missing field order isn't proof that the feed is progressive.
	interlaced := v == nil || v.Interlaced || (v.FieldOrder != "progressive" && v.ProbedInterlaced == nil)
	w, h := liveFit(f)
	var graph liveDecodeGraph
	var scaler, deinterlacer, pad string
	download := "nv12"
	if v != nil && (v.BitDepth > 8 || v.PixelFormat == "yuv420p10le" || v.PixelFormat == "p010le") {
		download = "p010le"
	}
	surface := route
	switch route {
	case AccelQSV:
		if hw.Device != "" {
			graph.input = []string{"-init_hw_device", "qsv=live:hw,child_device=" + hw.Device, "-hwaccel_device", "live"}
		}
		if feat.hasFilter("vpp_qsv") {
			scaler = "vpp_qsv=w=" + w + ":h=" + h + ":format=" + download
			if interlaced {
				scaler += ":deinterlace=advanced:rate=field"
			}
		}
	case AccelVAAPI:
		device := hw.Device
		if device == "" {
			device = DefaultVAAPIDevice
		}
		graph.input = []string{"-hwaccel_device", device}
		if feat.hasFilter("scale_vaapi") {
			scaler = "scale_vaapi=w=" + w + ":h=" + h + ":format=" + download
		}
		if feat.hasFilter("deinterlace_vaapi") {
			deinterlacer = "deinterlace_vaapi=mode=motion_adaptive:rate=field:auto=1"
		}
		pad = "pad_vaapi"
	case "cuda":
		if feat.hasFilter("scale_cuda") {
			scaler = "scale_cuda=w=" + w + ":h=" + h + ":format=" + download + ":passthrough=0"
		}
		deinterlacer = liveFieldFilter(feat, "bwdif_cuda", "yadif_cuda")
		pad = "pad_cuda"
	case AccelVideoToolbox:
		surface = "videotoolbox_vld"
		if feat.hasFilter("scale_vt") {
			scaler = "scale_vt=w=" + w + ":h=" + h
			if feat.scaleVTFormat {
				scaler += ":format=" + download
			}
		}
		deinterlacer = liveFieldFilter(feat, "bwdif_videotoolbox", "yadif_videotoolbox")
	case "d3d11va":
		surface = "d3d11"
		if hw.Name == AccelQSV {
			graph.input = []string{"-init_hw_device", intelD3D11Device, "-hwaccel_device", "dx"}
		} else {
			deinterlacer = liveFieldFilter(feat, hw.AMFDeinterlace)
			// scale_d3d11 accepts expressions. vpp_amf's integer dimensions
			// cannot preserve display aspect across a format change.
			if feat.hasFilter("scale_d3d11") {
				scaler = "scale_d3d11=width=" + w + ":height=" + h + ":format=" + download
			}
		}
	case "dxva2":
		surface = "dxva2_vld"
	default:
		return liveDecodeGraph{}
	}
	if !feat.hwaccels[route] || !feat.hasFilter("hwdownload") {
		return liveDecodeGraph{}
	}
	graph.input = append(graph.input, "-hwaccel", route, "-hwaccel_output_format", surface)
	if interlaced && deinterlacer != "" {
		graph.filters = append(graph.filters, deinterlacer)
	}
	graph.cpuDeinterlace = interlaced && deinterlacer == "" && (route != AccelQSV || scaler == "")
	// Resizing interlaced pictures before a CPU deinterlacer would mix fields.
	graph.cpuScale = scaler == "" || graph.cpuDeinterlace
	if !graph.cpuScale {
		graph.filters = append(graph.filters, scaler)
		if pad != "" && feat.hasFilter(pad) {
			graph.filters = append(graph.filters, livePad(pad, f))
			graph.gpuPad = true
		}
	}
	graph.filters = append(graph.filters, "hwdownload", "format="+download)
	return graph
}

func liveFieldFilter(feat features, candidates ...string) string {
	for _, name := range candidates {
		if feat.hasFilter(name) {
			return name + "=mode=send_field:deint=interlaced"
		}
	}
	return ""
}

func (m *Manager) liveDecodeRouteFor(st *hardwareState, v *core.StreamInfo) (route, fallback string) {
	switch st.hw.Name {
	case AccelNVENC:
		route = "cuda"
	case AccelAMF:
		route = "d3d11va"
	default:
		route = st.hw.Name
	}
	if cache, ok := st.feat.decode.(*decodeProbeCache); ok && v != nil {
		// Reuse the backend/device/codec/profile test without adding another
		// provider reader or delaying the tune. The first real decode and
		// graph configure also verify streams the sample cannot represent.
		ok, reason := cache.request(sourceDecodeKey(st.hw, v), nil, 0)
		if passed := cache.route(st.hw, v); ok && passed != "" {
			route = passed
		} else if strings.HasPrefix(reason, decodeFailurePrefix) {
			return "", "This video could not be decoded by the graphics hardware"
		}
	}
	return route, ""
}

func (m *Manager) startLiveDecoder(ctx context.Context, r DecoderRequest, u *url.URL) (Decoder, error) {
	st := m.hardware()
	if st.hw.Name == "" || st.hw.Name == AccelNone {
		return m.startRawDecoderFor(st, ctx, r, u, liveDecodeGraph{})
	}
	if r.LiveDecode == nil {
		r.LiveDecode = &LiveDecodeState{}
	}
	if r.LiveDecode.FallbackReason() != "" {
		return m.startRawDecoderFor(st, ctx, r, u, liveDecodeGraph{})
	}
	route, reason := m.liveDecodeRouteFor(st, r.InputVideo)
	graph := liveHardwareGraph(st.hw, st.feat, r, route)
	if len(graph.input) == 0 {
		if reason == "" {
			reason = "This FFmpeg build does not support the graphics hardware for live video input"
		}
		m.liveDecodeFallback(r, reason)
		return m.startRawDecoderFor(st, ctx, r, u, liveDecodeGraph{})
	}
	d, err := m.startRawDecoderFor(st, ctx, r, u, graph)
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		if errors.Is(err, errVAAPIUHDDecodeBusy) {
			m.log.Info("Using software decode while the UHD decoder is busy")
			return m.startRawDecoderFor(st, ctx, r, u, liveDecodeGraph{})
		}
		m.liveDecodeFallback(r, "The graphics hardware video reader could not start")
		return m.startRawDecoderFor(st, ctx, r, u, liveDecodeGraph{})
	}
	retry := &liveHardwareDecoder{manager: m, hw: st, life: ctx, request: r, input: u}
	retry.current.Store(d)
	return retry, nil
}

var errLiveHardware = errors.New("transcode: live hardware decoder or video filter failed")

// Stderr is read by FFmpeg's process waiter. Signal without waiting for any
// socket, frame consumer, log handler, or process exit.
func liveHardwareFault(line string) string {
	l := strings.ToLower(line)
	for _, failure := range []string{"failed setup for format", "no device available for decoder",
		"error creating a mfx session", "device setup failed for decoder", "failed to get hw surface",
		"mfx_err_device_failed", "cuda_error", "failed to sync surface"} {
		if strings.Contains(l, failure) {
			return "The graphics hardware could not decode this video"
		}
	}
	for _, failure := range []string{"impossible to convert between the formats", "error reinitializing filters",
		"failed to transfer data to output frame", "error while filtering", "failed to download frame"} {
		if strings.Contains(l, failure) {
			return "The graphics hardware could not resize or process this video"
		}
	}
	return ""
}

// Before the first picture, reopen the same grant with fresh sockets and
// timestamp queues. After delivery, let Steady splice using its existing
// live-edge reader and source-PTS replay guard.
type liveHardwareDecoder struct {
	manager   *Manager
	hw        *hardwareState
	life      context.Context
	request   DecoderRequest
	input     *url.URL
	current   atomic.Pointer[continuousDecoder]
	mu        sync.Mutex // serializes CPU startup with Close
	closed    bool
	delivered bool // single Next caller
}

func (d *liveHardwareDecoder) Next(ctx context.Context) (RawFrame, error) {
	dec := d.current.Load()
	frame, err := dec.Next(ctx)
	if err == nil {
		d.delivered = true
		return frame, nil
	}
	if dec.hardwareFault == nil || ctx.Err() != nil || d.life.Err() != nil {
		return frame, err
	}
	var reason string
	switch {
	case errors.Is(err, errLiveHardware):
		reason = dec.faultReason
	case errors.Is(err, ErrInputChanged) && dec.videoStarved.Load():
		reason = "The graphics hardware stopped delivering pictures after the video changed"
	case dec.processExited() && !errors.Is(err, io.EOF):
		reason = "The graphics hardware stopped processing the video"
	default:
		return frame, err
	}
	d.manager.liveDecodeFallback(d.request, reason)
	if d.delivered {
		dec.cancel()
		return frame, ErrInputChanged
	}
	cpu, err := d.startCPUDecoder(dec)
	if err != nil {
		return frame, err
	}
	return cpu.Next(ctx)
}

func (d *liveHardwareDecoder) startCPUDecoder(old *continuousDecoder) (*continuousDecoder, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, context.Canceled
	}
	if err := old.Close(); err != nil {
		return nil, err
	}
	cpu, err := d.manager.startRawDecoderFor(d.hw, d.life, d.request, d.input, liveDecodeGraph{})
	if err != nil {
		return nil, err
	}
	d.current.Store(cpu)
	return cpu, nil
}

func (d *liveHardwareDecoder) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	return d.current.Load().Close()
}

func (d *liveHardwareDecoder) StarvingErrors() (time.Duration, bool) {
	return d.current.Load().StarvingErrors()
}

func (d *liveHardwareDecoder) Diagnostics() string {
	return d.current.Load().Diagnostics()
}
