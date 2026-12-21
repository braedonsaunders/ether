package transcode

import "github.com/braedonsaunders/ether/internal/core"

type continuousQSVRoute struct {
	route   hardwareRoute
	encoder string
	height  int
	rate    rateControl
}

type continuousQSVMode uint8

const (
	continuousQSVDefault continuousQSVMode = iota
	continuousQSVCappedVBR
	continuousQSVExhausted
)

func (m *Manager) continuousQSVMode(accel core.HWAccel, plan continuousQSVRoute) continuousQSVMode {
	if accel.Name != AccelQSV || !contains(accel.QSVBitrateModes[plan.encoder], qsvVBR) {
		return continuousQSVDefault
	}
	m.qsvModeMu.Lock()
	defer m.qsvModeMu.Unlock()
	return m.continuousQSVModes[plan]
}

func continuousQSVRateFailure(accel core.HWAccel, stderr string) bool {
	spec := runSpec{Accel: accel}
	return qsvEncodeFailed(spec, stderr) || rateControlFailure(spec, stderr)
}

// Channel commands pass a target equal to maxrate in the default bitrate
// mode. QSV selects CBR for that pair. The existing capability probe qualifies
// VBR at a 3:4 target-to-peak ratio. Keep the channel's peak and VBV for VBR,
// and leave a strict cap out of the ICQ/LA-ICQ fallback path.
func applyContinuousQSVCappedVBR(spec *runSpec) {
	spec.QSVMode = qsvVBR
	spec.Rate.TargetKbps = spec.Rate.MaxrateKbps * 3 / 4
}

// A failed capped VBR child exhausts the same-device alternatives for this
// codec. Real device loss and unrelated failures stay on ordinary recovery.
func (m *Manager) noteContinuousQSVFailure(accel core.HWAccel, plan continuousQSVRoute, cappedVBR bool, stderr string) bool {
	if !contains(accel.QSVBitrateModes[plan.encoder], qsvVBR) || !continuousQSVRateFailure(accel, stderr) {
		return false
	}
	m.qsvModeMu.Lock()
	defer m.qsvModeMu.Unlock()
	if m.continuousQSVModes == nil {
		m.continuousQSVModes = make(map[continuousQSVRoute]continuousQSVMode)
	}
	if cappedVBR {
		m.continuousQSVModes[plan] = continuousQSVExhausted
	}
	if m.continuousQSVModes[plan] == continuousQSVExhausted {
		return false
	}
	m.continuousQSVModes[plan] = continuousQSVCappedVBR
	return true
}
