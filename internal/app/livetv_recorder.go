package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/livetv"
)

// Older full servers race for the lease. Giving them a head start would
// make placement worse, so wait until all live recorders participate.
func (a *App) placeRecordings(nodes []cluster.Node) bool {
	if a.privateProtocol() == 0 || a.deployment.getGuard() == nil {
		return false
	}
	self := a.cluster.Self().ID
	here := false
	servers := 0
	for _, n := range nodes {
		if n.Live && n.Caps.Roles.FullServer() {
			servers++
			// A recorder the viewer cannot reach must not reserve a line.
			if n.Caps.LiveTVRecorder == "" || !liveRelayMember(n) || n.ID != self && !a.livePortReady(n) {
				return false
			}
			here = here || n.ID == self
		}
	}
	return here && servers > 1
}

// Prefer the actual channel, then its only line, then the same server the
// next viewer would use. Include viewers newer than the last heartbeat.
func (a *App) preferredRecorder(ctx context.Context, id string, preference livetv.RecorderPreference) string {
	if !a.autoLiveRelay() {
		return ""
	}
	nodes, err := a.cluster.Nodes(ctx)
	if err != nil || !a.placeRecordings(nodes) {
		return ""
	}
	channel, account := livetv.ViewerRoute("channel", id), a.livetv.SingleLineHint(ctx, id)
	viewers := map[string]bool{}
	if a.playback != nil {
		for _, ps := range a.playback.RemoteSessions(ctx) {
			if ps.LiveChannel != nil && ps.LiveChannel.ID == id {
				viewers[ps.Node] = true
			}
		}
	}
	self := a.cluster.Self().ID
	for _, ps := range a.livetv.ViewingSessions() {
		if ps.LiveChannel != nil && ps.LiveChannel.ID == id {
			viewers[self] = true
		}
	}
	best, rank := "", 4
	for _, n := range nodes {
		if !n.Live || n.Draining || !n.Caps.LiveTVWorker || n.Caps.LiveTVRecorder == "" || n.LastSeenAge(time.Now()) >= 10*time.Second {
			continue
		}
		var score int
		switch {
		case viewers[n.ID] || slices.Contains(n.Caps.LiveTVInputs, channel):
			score = 1
		case preference != livetv.RequireRecorderChannel && account != "" && slices.Contains(n.Caps.LiveTVInputs, account):
			score = 2
		case preference == livetv.PreferRecorderCard && takesLiveTune(nodes, n):
			score = 3
		default:
			continue
		}
		if score < rank || score == rank && livetv.ViewerRoute(id, n.ID) < livetv.ViewerRoute(id, best) {
			best, rank = n.ID, score
		}
	}
	return best
}

func (a *App) recordingTarget(ctx context.Context, channel string, preference livetv.RecorderPreference) string {
	if kept := a.members.Load(); kept == nil || !a.placeRecordings(kept.nodes) {
		return ""
	}
	if preference == livetv.RequireRecorderInput && a.livetv.KeepsLiveInput(ctx, channel) {
		return ""
	}
	target := a.preferredRecorder(ctx, channel, preference)
	if target == a.cluster.Self().ID {
		return ""
	}
	return target
}

func (a *App) wakeRecording(ctx context.Context, target string, tx *sql.Tx) error {
	raw, _ := json.Marshal(liveTVNotice{Kind: "record", NodeID: target})
	if tx == nil {
		return a.cluster.Publish(ctx, liveTVNoticeTopic, raw)
	}
	publisher, ok := a.cluster.(cluster.TxPublisher)
	if !ok {
		return errors.New("recording handoff requires transactional notifications")
	}
	return publisher.PublishTx(ctx, tx, liveTVNoticeTopic, raw)
}

// A running recording has one holder. Even a draining server or one
// whose port has not been probed since startup can stop that attempt.
func (a *App) stopRemoteRecording(ctx context.Context, recorder, job, generation string) error {
	if !a.autoLiveRelay() {
		return livetv.ErrDVRRecordingElsewhere
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	nodes, err := a.cluster.Nodes(ctx)
	if err != nil {
		return err
	}
	for _, n := range nodes {
		if liveRelayMember(n) && n.Caps.LiveTVRecorder == recorder {
			stopped, err := sendLiveTVWorker[bool](ctx, a, "stop-recording", liveTVWorkRequest{target: &n, ID: job, Generation: generation})
			if err == nil && stopped {
				return nil
			}
			break
		}
	}
	return livetv.ErrDVRRecordingElsewhere
}

// The lease lasts longer than membership. A missing boot can be shown
// as interrupted before the next scheduler is permitted to take over.
func (a *App) recorderGone(tag string) bool {
	members := a.members.Load()
	if members == nil || !a.autoLiveRelay() {
		return false
	}
	for _, n := range members.nodes {
		if n.Caps.LiveTVRecorder == tag || (n.Caps.Roles.FullServer() && n.Caps.LiveTVRecorder == "") {
			return false
		}
	}
	return true
}
