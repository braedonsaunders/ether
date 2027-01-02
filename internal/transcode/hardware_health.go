package transcode

import (
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

// OnChange registers an additional callback invoked (outside m.mu) whenever
// owner-visible transcoder capability or hardware encoder health changes.
func (m *Manager) OnChange(fn func()) {
	if m == nil || fn == nil {
		return
	}
	m.mu.Lock()
	m.onChangeHooks = append(m.onChangeHooks, fn)
	m.mu.Unlock()
}

func (m *Manager) notifyChange() {
	if m == nil {
		return
	}
	if m.opts.onChange != nil {
		m.opts.onChange()
	}
	m.mu.Lock()
	hooks := slices.Clone(m.onChangeHooks)
	m.mu.Unlock()
	for _, fn := range hooks {
		fn()
	}
}

// workingHardwareEncoder evaluates current hardware encoder usability without
// mutating tracked health state or invoking onChange callbacks.
func (m *Manager) workingHardwareEncoder() bool { return len(m.workingHardware()) > 0 }

// workingHardware lists the devices that can encode now.
func (m *Manager) workingHardware() []*hardwareState {
	if m == nil {
		return nil
	}
	st := m.currentHardware()
	if st == nil || st.detectErr != "" {
		return nil
	}
	m.mu.Lock()
	off := m.closed || m.cfg.VideoEncodeBlocked() || m.cfg.VideoTranscodingOff()
	m.mu.Unlock()
	if off {
		return nil
	}
	var working []*hardwareState
	for _, dev := range st.devices() {
		if dev != nil && dev.hw.Name != "" && dev.hw.Name != AccelNone && len(dev.hw.Encoders) != 0 {
			working = append(working, dev)
		}
	}
	return working
}

// ToneMapsOnProcessor reports that the processor would decode this film or take
// the HDR out of its picture for d: no graphics card encodes now, or none of
// those that do has all of it on the card. It answers from what is known about
// the hardware; a card that was not tried yet counts as the processor.
func (m *Manager) ToneMapsOnProcessor(info core.MediaInfo, d core.Decision) bool {
	if m == nil || !m.HardwareDetected() {
		return false
	}
	return !slices.ContainsFunc(m.workingHardware(), func(st *hardwareState) bool {
		spec := runSpec{Info: info, Decision: d, Accel: st.hw, Features: st.feat}
		if !spec.usesHW() {
			return false
		}
		plan := planVideo(spec, info.Video())
		return plan.err == nil && hasHardwareDecode(plan.inputArgs) && hardwareToneGraph(plan)
	})
}

// refreshHardwareHealth reports whether a hardware encoder works, and whether
// that has changed since the last observation.
func (m *Manager) refreshHardwareHealth() (working bool, changed bool) {
	if m == nil {
		return false, false
	}
	next := m.workingHardwareEncoder()
	m.mu.Lock()
	changed = !m.closed && m.hwWorkingKnown && m.hwLastWorking != next
	m.hwLastWorking = next
	m.hwWorkingKnown = true
	m.mu.Unlock()
	return next, changed
}

// WorkingHardwareEncoder reports whether this manager currently has at least
// one detected, usable hardware video encoder, whether hwAccel is "auto" or
// names an accelerator. A change is told to the onChange hooks.
func (m *Manager) WorkingHardwareEncoder() bool {
	if m == nil {
		return false
	}
	working, changed := m.refreshHardwareHealth()
	if changed {
		m.notifyChange()
	}
	return working
}

func (m *Manager) syncHardwareHealth() bool {
	_, changed := m.refreshHardwareHealth()
	return changed
}
