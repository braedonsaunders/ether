package transcode

import (
	"context"
	"time"
)

// Shared executors copy facts, never the parent's worker, decoder cache,
// lifetime, or in-flight probes. Constructing one requires no cache I/O.
func (m *Manager) copyHardwareFacts(source *hardwareState) *hardwareState {
	var copies []*hardwareState
	for _, device := range source.devices() {
		facts := cachedHardwareDevice{Features: saveHardwareFeatures(device.feat)}
		if c, ok := device.feat.decode.(*decodeProbeCache); ok {
			c.mu.Lock()
			facts.Decode = c.hardwareVerdictsLocked()
			c.mu.Unlock()
		}
		detector := hwDetector{runner: m.runner, ffmpeg: device.ffmpeg, goos: device.feat.goos, log: m.log}
		st := m.makeHardwareState(context.Background(), detector, device.ffprobe, device.version, facts.Features.restore(), device.hw, nil, false, false, &facts)
		st.doviTool = device.doviTool
		copies = append(copies, st)
	}
	st := copies[0]
	st.configuredEncoderFamily, st.reason, st.detectErr = source.configuredEncoderFamily, source.reason, source.detectErr
	st.videoEncoderUnavailable, st.pending = source.videoEncoderUnavailable, source.pending
	st.alternatives = copies[1:]
	return st
}

func (m *Manager) watchHardwareSource(parent *Manager, current *hardwareState) {
	m.hardwareSourceDone = make(chan struct{})
	go func() {
		defer close(m.hardwareSourceDone)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		var verdicts uint64
		for {
			select {
			case <-m.stop:
				return
			case <-ticker.C:
			}
			source := parent.currentHardware()
			nextVerdicts := parent.hardwareVerdictRevision.Load()
			if source == current {
				relaySharedObservations(m.currentHardware(), source)
				if verdicts != nextVerdicts {
					copySharedMeasurements(m.currentHardware(), source)
					verdicts = nextVerdicts
				}
				continue
			}
			next := m.copyHardwareFacts(source)
			m.mu.Lock()
			if m.closed {
				m.mu.Unlock()
				next.close()
				return
			}
			old := m.state.Swap(next)
			m.retired = append(m.retired, old)
			m.mu.Unlock()
			current = source
			verdicts = nextVerdicts
			m.closeRetiredHardwareIfIdle()
		}
	}()
}

// Pass measurements as format keys. The parent supplies its own runners,
// paths and quiet gate; the private executor never starts a probe.
func relaySharedObservations(private, parent *hardwareState) {
	dst, src := parent.devices(), private.devices()
	if len(dst) != len(src) {
		return
	}
	for i, device := range src {
		owner := dst[i]
		if routeFor(device.hw) != routeFor(owner.hw) {
			continue
		}
		fromDecode, fromOK := device.feat.decode.(*decodeProbeCache)
		toDecode, toOK := owner.feat.decode.(*decodeProbeCache)
		if fromOK && toOK {
			fromDecode.mu.Lock()
			observed := fromDecode.observed
			fromDecode.observed = nil
			fromDecode.mu.Unlock()
			if len(observed) != 0 {
				toDecode.mu.Lock()
				for key, sample := range observed {
					if key.operation == "" && (toDecode.pending[key] == nil || sample.force) {
						toDecode.observeLocked(key, nil, sample.force)
					}
				}
				toDecode.mu.Unlock()
			}
		}
	}
}

func copySharedMeasurements(target, source *hardwareState) {
	src, dst := source.devices(), target.devices()
	if len(src) != len(dst) {
		return
	}
	for i := range src {
		from, fromOK := src[i].feat.decode.(*decodeProbeCache)
		to, toOK := dst[i].feat.decode.(*decodeProbeCache)
		if !fromOK || !toOK {
			continue
		}
		from.mu.Lock()
		facts := from.hardwareVerdictsLocked()
		from.mu.Unlock()
		to.mu.Lock()
		to.restoreHardwareCache(cachedHardwareDevice{Decode: facts})
		to.mu.Unlock()
	}
}
