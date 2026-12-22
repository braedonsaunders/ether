package transcode

import "github.com/braedonsaunders/ether/internal/core"

type continuousQSVRoute struct {
	route       hardwareRoute
	encoder     string
	height      int
	bitrateKbps int
	rate        rateControl
}

func continuousQSVPlan(accel core.HWAccel, encoder string, height int, req EncoderRequest) continuousQSVRoute {
	return continuousQSVRoute{
		route: routeFor(accel), encoder: encoder, height: height,
		bitrateKbps: req.Decision.BitrateKbps, rate: continuousVideoRate(req),
	}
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

// The scheduler calls this after retiring the previous process and choosing
// the next unused sequence in the current output. Only retry its exact plan.
func (e *continuousEncoder) tryContinuousQSVRecovery(old *continuousChild, failure error, seq, tick, offset int64) (*continuousChild, error) {
	if old.rtx || !old.hardware || e.forceCPU || old.accel.Name != AccelQSV || e.ctx.Err() != nil {
		return nil, nil
	}
	enc, hardware := videoEncoder(e.req.Decision.VideoCodec, old.accel, e.hardware().feat)
	_, height := outputSize(e.req.Source.Width, e.req.Source.Height, e.req.Decision.MaxHeight)
	plan := continuousQSVPlan(old.accel, enc, height, e.req)
	if !hardware || plan != old.qsvPlan || !e.m.noteContinuousQSVFailure(old.accel, plan, old.qsvCappedVBR, failure.Error()) {
		return nil, nil
	}
	child, err := e.startOrdinaryChildOn(seq, tick, offset, &plan.route)
	if err == nil {
		e.m.log.Info("continuous Quick Sync retry on the same device", "session", e.req.SessionID,
			"device", old.accel.Device, "encoder", enc, "height", height, "maxrate_kbps", plan.rate.MaxrateKbps, "seq", seq)
	}
	return child, err
}
