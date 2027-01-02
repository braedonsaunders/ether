package transcode

import "github.com/braedonsaunders/ether/internal/core"

func stereoVideo(info core.MediaInfo) bool {
	v := info.Video()
	return v != nil && v.Stereo3D != "" && v.Stereo3D != "2D"
}

// AdmitDecision checks whether a planned delivery decision can be built by this
// transcoder without starting a process or reserving a slot.
func (m *Manager) AdmitDecision(info core.MediaInfo, d core.Decision) error {
	return m.admitDecisionFor(m.hardware(), info, d)
}

func (m *Manager) admitDecisionFor(st *hardwareState, info core.MediaInfo, d core.Decision) error {
	if !d.AudioCopy && d.AudioSampleRate == noCompatibleAudioRate {
		return &GraphError{Message: "This player requires an audio sample rate the server cannot provide."}
	}
	if stereoVideo(info) && d.Kind != core.DecisionDirectPlay && d.EncodesVideo(info) {
		return core.ErrStereoVideoEncode
	}
	if m == nil || !d.EncodesVideo(info) {
		return nil
	}
	v := info.Video()
	if v != nil && v.DolbyVision && v.DolbyVisionProfile == 5 && !d.VideoCopy && !st.feat.hasFilter("tonemapx") {
		return &GraphError{Message: toneMapUnavailableMessage()}
	}
	err := graphFailure(runSpec{Info: info, Decision: d, Accel: st.hw, Features: st.feat})
	if err == nil {
		return nil
	}
	for _, other := range st.alternatives {
		alternate := runSpec{Info: info, Decision: d, Accel: other.hw, Features: other.feat, waitDecode: d.ToneMap}
		if alternate.usesHardwarePipeline() && graphFailure(alternate) == nil {
			return nil
		}
	}
	return err
}
