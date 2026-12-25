package playback

import (
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
)

// keptCopy reports a resolution of the copy that t is kept with, from a debrid
// account or from Usenet. It opens and plays as it was kept: nothing races it, since
// another release could be acquired beside it.
func (m *Manager) keptCopy(t *core.Title, res *core.Resolution) bool {
	if res == nil {
		return false
	}
	if res.KeptCopy || heldSource(res) {
		return true
	}
	// A remembered pick of it does not come from the kept copy's own stage.
	r, ok := m.deps.Resolver.(interface {
		KeptWith(*core.Title, core.Release) bool
	})
	return ok && r.KeptWith(t, res.Release)
}

// heldSource reports a resolution whose payload was opened from a recorded
// Keep item (debrid Payload.Held).
func heldSource(res *core.Resolution) bool {
	if res == nil || !debrid.IsPayload(res.NZB) {
		return false
	}
	p, err := debrid.DecodePayload(res.NZB)
	return err == nil && p.Held
}
