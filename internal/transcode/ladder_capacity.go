package transcode

import (
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const ladderRealtimeMargin = 1.3

// ladderCapacity is evaluated at session creation. Later samples can inform
// another session without changing this session's advertised renditions.
type ladderCapacity struct {
	manager  *Manager
	hardware *hardwareState
	request  core.HLSRequest
	protocol string
	session  string
}

func (c ladderCapacity) rejection(d core.Decision) string {
	info := c.request.Info
	v := info.Video()
	if v == nil || !d.EncodesVideo(info) || enhancementSelected(d) {
		return ""
	}
	// A rendition can first be requested after the opening segment. Include
	// decode guards that apply to a restart inside a transport-stream GOP.
	start := max(c.request.StartOffset, c.request.FirstSegmentAt, time.Nanosecond)
	spec := runSpec{Info: info, Decision: d, Protocol: c.protocol, Start: start, AdaptiveHLS: c.request.AdaptiveHLS}
	for i, device := range c.hardware.devices() {
		candidate := spec
		candidate.Accel, candidate.Features = device.hw, device.feat
		c.manager.guardDecode(&candidate, c.request.ReleaseID)
		if !candidate.usesHardwarePipeline() || i > 0 && !candidate.canGPUDecode() && !candidate.SoftwareDecode && !candidate.startupAVCHybrid() {
			continue
		}
		if reason, usable := c.route(candidate, device, i > 0); usable {
			return reason
		}
	}
	spec.Accel, spec.Features = core.HWAccel{Name: AccelNone}, c.hardware.feat
	reason, _ := c.route(spec, c.hardware, false)
	return reason
}

func (c ladderCapacity) route(spec runSpec, st *hardwareState, alternate bool) (reason string, usable bool) {
	v := spec.Info.Video()
	plan := planVideo(spec, v)
	encoder, hardwareEncode := spec.videoEncoder()
	pic := planPicture(spec, v, spec.Decision.VideoCodec)
	hardwareTone := hardwareToneGraph(plan)
	hardwareDecode := hasHardwareDecode(plan.inputArgs)
	if plan.err != nil || alternate && !spec.startupAVCHybrid() && pic.tonemap && !hardwareTone ||
		spec.startupAVCHybrid() && !hardwareDecode && !hardwareTone {
		return "", false
	}
	cmd := Command{
		Args:           append(plan.inputArgs, "-filter_complex", plan.graph, "-c:v", encoder),
		hardwareDevice: spec.Accel.Device, hardwareLoad: spec.hardwareLoad(),
	}
	if hardwareEncode {
		return "", true // how fast the card was before is not asked
	}
	speed := c.manager.measuredEncodeSpeed(spec, cmd)
	if speed > 0 {
		if speed < ladderRealtimeMargin {
			return fmt.Sprintf("%s route measured %.2fx (requires %.1fx)", encoder, speed, ladderRealtimeMargin), true
		}
		return "", true
	}
	if pic.w > 1920 || pic.h > 1080 {
		switch {
		case !hardwareDecode && pic.tonemap && !hardwareTone:
			return fmt.Sprintf("%s with software decode and CPU tone mapping needs a speed measurement above 1080p", encoder), true
		default:
			return fmt.Sprintf("%s software encode needs a speed measurement above 1080p", encoder), true
		}
	}
	return "", true
}

func (c ladderCapacity) capBase(d core.Decision) (core.Decision, string) {
	reason := c.rejection(d)
	if reason == "" {
		return d, ""
	}
	spec := runSpec{Info: c.request.Info, Decision: d}
	for _, box := range []int{1080, 720, 480, 360, 240} {
		w, h := decisionOutputSize(c.request.Info.Video(), spec.Decision)
		targetW, targetH := fitRungBox(c.request.Info.Video(), box)
		if targetW >= w && targetH >= h {
			continue
		}
		spec.Decision = lowerEncodeDecision(spec, targetH, lowerQualityForSpeed)
		if c.rejection(spec.Decision) == "" {
			break
		}
	}
	// Keep a playable base even if every measured encode is below the
	// switching margin. The remaining measured-slow rungs stay unadvertised.
	return spec.Decision, reason
}
