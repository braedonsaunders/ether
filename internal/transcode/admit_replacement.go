package transcode

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
)

// AdmitReplacement reports beforehand that StartHLS would refuse the picture of req,
// which is to take the place of the session with the same ID. So that session can
// go on instead of ending for nothing. Its own place on the card counts as free: a card
// with room for one film can change it. Nil promises nothing, the start decides.
func (m *Manager) AdmitReplacement(ctx context.Context, req core.HLSRequest) error {
	d, proto := req.Decision, req.Protocol
	if proto == core.ProtocolDASH {
		d = dashDecision(req.Info, d)
	}
	if req.LiveInput || req.ArchiveInput || enhancementSelected(d) || !d.EncodesVideo(req.Info) {
		return nil
	}
	hw := m.hardware()
	if err := m.admitReplacementDecisionFor(hw, req.Info, d, req.SessionID); err != nil && (proto == core.ProtocolHTTP || !errors.Is(err, ErrVAAPIToneCapacity)) {
		return err
	}
	if proto == core.ProtocolHTTP {
		return nil // it has its own admission
	}
	spec := runSpec{hardwareOwner: hardwareOwner{m, req.SessionID}, Info: req.Info, Decision: d, Start: req.StartOffset, AdaptiveHLS: req.AdaptiveHLS, Protocol: proto,
		tryUnmeasuredSoftware: req.TryUnmeasuredSoftware}
	smaller := !req.QualityPinned && req.Resume == nil && req.RecoveryStart == nil
	managed := m.managesContinuation(hw, spec)
	if managed {
		var err error
		_, spec, err = m.reserveContinuation(ctx, hw, spec, nil, req.SessionID, smaller, req.QualityPinned, func(spec *runSpec, _ *hardwareState) {
			m.guardDecode(spec, req.ReleaseID)
		})
		if err != nil {
			return err
		}
		defer spec.hardwareReservation.release()
	} else {
		spec.Accel, spec.Features = core.HWAccel{Name: AccelNone}, hw.feat
	}
	if _, hardware := spec.videoEncoder(); hardware {
		return nil
	}
	speed := m.measuredEncodeSpeed(spec, continuationCommand(spec))
	switch {
	case softwareEncodeFits(spec, speed),
		speed == 0 && !managed && proto != core.ProtocolDASH && !req.AdaptiveHLS && req.Resume == nil && req.RecoveryStart == nil &&
			d.VideoCodec == "h264" && d.H264Level > 0: // startHLS lets it try
		return nil
	case smaller:
		_, err := m.autoSoftwareQuality(spec, false)
		return err
	}
	return softwarePlaybackRefusal(spec, speed)
}

// FixedQualityRefusal is why StartHLS would refuse exactly this picture whatever
// else runs: only the processor could encode it, and nothing shows that it is
// quick enough. A card that is merely busy is no refusal.
func (m *Manager) FixedQualityRefusal(info core.MediaInfo, d core.Decision) error {
	if enhancementSelected(d) || !d.EncodesVideo(info) {
		return nil
	}
	hw := m.hardware()
	spec := runSpec{Info: info, Decision: d, Protocol: core.ProtocolHLS}
	if hw.pending || m.managesContinuation(hw, spec) {
		return nil // before the first detection a card may still come
	}
	spec.Accel, spec.Features = core.HWAccel{Name: AccelNone}, hw.feat
	speed := m.measuredEncodeSpeed(spec, continuationCommand(spec))
	if softwareEncodeFits(spec, speed) || speed == 0 && d.VideoCodec == "h264" && d.H264Level > 0 {
		return nil
	}
	return softwarePlaybackRefusal(spec, speed)
}
