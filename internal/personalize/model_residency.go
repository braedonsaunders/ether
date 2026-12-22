package personalize

import "time"

// Keep the shared model warm. An inactive viewer's decoded recommendation
// model can be dropped independently of its committed publication.
const idleViewerModelAge = 30 * time.Minute

type viewerModelResidency struct {
	usedAt          time.Time
	releasedVersion uint64
}

func (e *Engine) touchViewerModelLocked(id int64) {
	state := e.modelResidency[id]
	e.setViewerModelResidencyLocked(id, state)
}

func (e *Engine) setViewerModelResidencyLocked(id int64, state viewerModelResidency) {
	if e.modelResidency == nil {
		e.modelResidency = make(map[int64]viewerModelResidency)
	}
	state.usedAt = e.now()
	e.modelResidency[id] = state
}

// noteInstalledViewerModelLocked reports whether this is a new publication
// locally. Reopening the identical artifact does not settle new Home work.
func (e *Engine) noteInstalledViewerModelLocked(id int64, version uint64) bool {
	if id <= 0 {
		return true
	}
	state := e.modelResidency[id]
	settled := state.releasedVersion != version || version == 0
	e.setViewerModelResidencyLocked(id, viewerModelResidency{})
	return settled
}

func (e *Engine) releaseIdleViewerModelsLocked(now time.Time) {
	for id, state := range e.modelResidency {
		if now.Sub(state.usedAt) < idleViewerModelAge || e.flights[id] != nil {
			continue
		}
		m := e.models[id]
		if m == nil {
			if state.releasedVersion == 0 {
				delete(e.modelResidency, id)
			}
			continue
		}
		if m.version == 0 || m.publishedInputAt.IsZero() {
			continue
		}
		delete(e.models, id)
		delete(e.pageModels, id)
		state.releasedVersion = m.version
		e.modelResidency[id] = state
	}
}
