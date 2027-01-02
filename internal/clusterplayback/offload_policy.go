package clusterplayback

import "github.com/braedonsaunders/ether/internal/core"

// fullServerSupportsRequest enforces the static request-kind gate for full
// servers: only video transcodes are offloaded; remux, video-copy, and
// audio-only transcodes remain local. Specialist deployments
// (FullServerOffload == false) are unaffected.
func (r *Runtime) fullServerSupportsRequest(q core.HLSRequest) bool {
	if !r.o.FullServerOffload {
		return true
	}
	return q.Decision.Kind == core.DecisionTranscode && q.Decision.EncodesVideo(q.Info)
}

// stays returns why q may not go to another server, or nil. A server whose card
// has room converts its own viewers' films without a network hop. While it
// converts something, it gives the next one to a server that converts fewer.
func (r *Runtime) stays(q core.HLSRequest) error {
	if !r.o.FullServerOffload {
		return nil
	}
	if !r.fullServerSupportsRequest(q) {
		return ErrNoEligibleTarget
	}
	if converting, room := r.ownCard(q); room && converting == 0 {
		return ErrKeptHere
	}
	return nil
}

// ownCard reports how many videos this server converts for plays other than
// q's, and whether its card has room for another. A server that shares no card
// has no room.
func (r *Runtime) ownCard(q core.HLSRequest) (converting int, room bool) {
	if !r.o.FullServerOffload || r.o.LocalAccepting == nil || !r.o.LocalAccepting() || r.o.LocalBusy != nil && r.o.LocalBusy() {
		return 0, false
	}
	if r.o.LocalConverting != nil {
		converting = r.o.LocalConverting(q.SessionID, q.ActivitySourceID)
	}
	return converting, true
}
