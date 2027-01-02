package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

// Owner status presents one row per viewer, including passthrough IPTV.
// Programme sources stay private to the playout service.
type ownerPlayback struct {
	core.Playback
	app *App
}

// Sessions lists every node's visible sessions for a request.
func (p ownerPlayback) Sessions(ctx context.Context) []*core.PlaySession {
	return p.sessionsWhere(ctx, core.SessionVisible)
}

// frontendActivitySessions shares one source snapshot across the native and
// projected protocol views of the same request.
func (a *App) frontendActivitySessions(ctx context.Context) []*core.PlaySession {
	rows, _ := reqmemo.Do(ctx, "frontend:activity-sessions", func() ([]*core.PlaySession, error) {
		return (ownerPlayback{Playback: a.playback, app: a}).Sessions(ctx), nil
	})
	return rows
}

func (p ownerPlayback) consoleSessions(ctx context.Context) []*core.PlaySession {
	return p.sessionsWhere(ctx, core.SessionConsoleVisible)
}

// sessionsWhere is this node's sessions plus the other nodes' ones. The
// shared session registry is the one source for other nodes, a placed Live
// TV node included: that node writes each viewing unit there under its own
// node ID. Asking the Live TV node for its viewers as well listed every
// placed stream twice and doubled every count built on this list (#1740).
func (p ownerPlayback) sessionsWhere(ctx context.Context, keep func(*core.PlaySession) bool) []*core.PlaySession {
	out := p.localSessionsWhere(keep)
	// Other cluster nodes' streams (nil on a standalone server).
	if p.app != nil && p.app.playback != nil {
		if ctx == nil {
			ctx = context.Background()
		}
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		for _, s := range p.app.playback.RemoteSessions(ctx) {
			if keep(s) {
				out = append(out, s)
			}
		}
	}
	return out
}

// activeSessions returns only actively playing sessions under the shared
// liveness rule (excluding paused, away, starting/abandoned, idle, and stopped).
func (p ownerPlayback) activeSessions(ctx context.Context) []*core.PlaySession {
	all := p.Sessions(ctx)
	out := make([]*core.PlaySession, 0, len(all))
	for _, s := range all {
		if core.SessionActiveStream(s) && !liveProgrammeSource(s) {
			out = append(out, s)
		}
	}
	return out
}

// localSessions is this node's share of Sessions: in-memory snapshots only,
// no cluster calls, excluding away sessions.
func (p ownerPlayback) localSessions() []*core.PlaySession {
	return p.localSessionsWhere(core.SessionVisible)
}

// localConsoleSessions includes non-expired away sessions so Overview and
// Activity can render them outside the active Now Playing list.
func (p ownerPlayback) localConsoleSessions() []*core.PlaySession {
	return p.localSessionsWhere(core.SessionConsoleVisible)
}

func (p ownerPlayback) localSessionsWhere(keep func(*core.PlaySession) bool) []*core.PlaySession {
	var live []*core.PlaySession
	backends := []core.Playback{p.Playback}
	if p.app != nil {
		if p.app.livetv != nil {
			live = p.app.livetv.DisplayedSessions()
		}
		if p.app.brokerPlayback != nil {
			backends = append(backends, p.app.brokerPlayback)
		}
		if p.app.spikeLibrary != nil {
			backends = append(backends, p.app.spikeLibrary.Playback())
		}
	}

	var rows []*core.PlaySession
	seen := make(map[string]int)
	add := func(s *core.PlaySession) {
		if s == nil {
			return
		}
		if i, exists := seen[s.ID]; exists {
			if core.SessionActiveStream(s) && !core.SessionActiveStream(rows[i]) {
				rows[i] = s
			}
			return
		}
		seen[s.ID] = len(rows)
		rows = append(rows, s)
	}
	encoderOwner := make(map[string]string)
	liveIDs := make(map[string]bool, len(live))
	for _, s := range live {
		add(s)
		liveIDs[s.ID] = true
		for _, id := range s.DeliveryEncoderIDs {
			encoderOwner[id] = s.ID
		}
	}
	if p.app != nil && p.app.frontends != nil && p.app.frontends.broker != nil {
		for _, s := range p.app.frontends.broker.ShortMediaSessions() {
			add(s)
		}
	}
	for _, backend := range backends {
		var snapshots []*core.PlaySession
		if manager, ok := backend.(*playback.Manager); ok {
			if manager != nil {
				snapshots = manager.ActivitySessions()
			}
		} else if backend != nil {
			snapshots = backend.Sessions()
		}
		for _, s := range snapshots {
			if s != nil && liveIDs[s.PlaybackGroup] {
				i := seen[s.PlaybackGroup]
				if core.SessionActiveStream(s) && !liveProgrammeSource(s) && !core.SessionActiveStream(rows[i]) {
					row := *rows[i]
					row.Liveness = core.SessionLivenessPlaying
					rows[i] = &row
				}
				continue
			}
			if s != nil && liveProgrammeSource(s) {
				continue // Ether reads for a channel: nobody pressed this
			}
			add(s)
		}
	}
	if p.app != nil && p.app.stats != nil {
		for _, resumed := range p.app.stats.RestartedSessions() {
			matched := false
			for _, row := range rows {
				if row.UserID == resumed.UserID && row.Key == resumed.Key &&
					row.Client.Protocol == resumed.Client.Protocol &&
					(row.ClientID == resumed.ClientID || row.Client.ClientID == resumed.ClientID) &&
					keep(row) {
					matched = true
					break
				}
			}
			if !matched {
				add(resumed)
			}
		}
	}

	if p.app != nil && p.app.transcoder != nil {
		for _, enc := range p.app.transcoder.ActiveMediaSessions() {
			id := enc.ID
			if ownerID := encoderOwner[id]; ownerID != "" {
				id = ownerID
			} else if enc.ActivitySourceID != "" {
				id = enc.ActivitySourceID
			} else if f := p.app.frontends; f != nil && f.broker != nil {
				if source := f.broker.EncoderPlayback(id); source != nil {
					id = source.ID
				}
			}
			if i, ok := seen[id]; ok {
				source := rows[i]
				if !core.SessionPaused(source) && !core.SessionAway(source) && !core.SessionActiveStream(source) {
					row := *source
					row.PreparedOnly = false
					row.Liveness = core.SessionLivenessPlaying
					row.Encoder = enc.Encoder
					row.Decision = enc.Decision
					row.DecisionVideoCopy, row.DecisionAudioCopy = enc.DecisionVideoCopy, enc.DecisionAudioCopy
					rows[i] = &row
				}
				continue
			}
			// A bare encoder can be a cluster worker or a retired input. Only
			// standalone clips supply their own playback identity.
			if enc.Key != 0 && enc.TitleName != "" && enc.UserID != 0 {
				add(enc)
			}
		}
	}
	out := make([]*core.PlaySession, 0, len(rows))
	for _, s := range rows {
		if keep(s) {
			out = append(out, s)
		}
	}
	return out
}

// liveProgrammeSource reports Ether's own reading of a film for a channel. The
// channel's viewers are listed; this is not one of them.
func liveProgrammeSource(s *core.PlaySession) bool {
	return core.IsChannelInput(s.ClientID) || core.IsChannelInput(s.Client.ClientID)
}

func (p ownerPlayback) Session(ctx context.Context, id string) (*core.PlaySession, bool) {
	for _, s := range p.consoleSessions(ctx) {
		if s.ID == id {
			return s, true
		}
	}
	return nil, false
}

const ownerStopMessage = "The server owner has ended this stream."

// A routed session can be addressed directly even after its registry
// row disappears. The worker decides whether anything remains to stop.
func (a *App) ownerStopTarget(id string) bool {
	if livetv.SessionRoute(id) != "" && a.autoLiveRelay() {
		return true
	}
	_, ok := (ownerPlayback{Playback: a.playback, app: a}).Session(context.Background(), id)
	return ok
}

func (a *App) stopOwnerSession(id string) error {
	return a.terminateSession(context.Background(), id, "owner", "owner_stopped", ownerStopMessage)
}

// stopOwnerSessionWithReason stops a session with a custom client-visible
// message (Flows' playback.stop_session action, Plex terminate). It shares
// terminateSession's single stop path, so playback.session.terminated fires
// exactly once.
func (a *App) stopOwnerSessionWithReason(ctx context.Context, id, reason string) error {
	if strings.TrimSpace(reason) == "" {
		reason = ownerStopMessage
	}
	return a.terminateSession(ctx, id, "owner", "owner_stopped", reason)
}

func (a *App) terminateSession(ctx context.Context, id, actor, reason, message string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var viewerID int64
	var node string
	var live bool
	if ps, ok := (ownerPlayback{Playback: a.playback, app: a}).Session(ctx, id); ok && ps != nil {
		viewerID, node, live = ps.UserID, ps.Node, ps.LiveChannel != nil
	}
	// The broker keeps the original ID through takeover. Activity on
	// the replacement reports the new source. Stop both by their own ID.
	public := id
	retired, err := a.stopOwnerLive(ctx, id, viewerID)
	if err != nil {
		return err
	}
	routed, current := a.routedPlay(id)
	if retired != nil {
		public, id = retired.id, retired.current
		node = retired.worker
	} else if routed != nil {
		id = current
	} else if routed = a.publicPlay(id); routed != nil {
		public = routed.id
	}
	var brokerStopped bool
	if a.frontends != nil {
		a.frontends.noteOwnerStop(public, message)
		if a.frontends.broker != nil {
			brokerStopped = a.frontends.broker.StopPlayback(ctx, public)
		}
	}
	var stopErr error
	handled := false
	if !a.liveTVRemote() && a.liveSessionRemote(id) {
		in := liveTVWorkRequest{ID: id}
		if retired != nil {
			_, stopErr = sendLiveTVWorker[any](ctx, a, "owner-stop", in)
		} else {
			_, stopErr = callLiveTVWorker[any](ctx, a, "owner-stop", in)
		}
		// The broker above can already have retired this exact source.
		// If the answer was lost, verify on its owner. A failed check
		// cannot establish that the viewer is gone.
		if errors.Is(stopErr, core.ErrNotFound) {
			if viewerID == 0 {
				return nil
			}
			stopErr = nil
		} else if errors.Is(stopErr, core.ErrNotAvailable) {
			check, cancel := context.WithTimeout(ctx, 2*time.Second)
			running, err := sendLiveTVWorker[bool](check, a, "running", in)
			cancel()
			switch {
			case err != nil:
				stopErr = fmt.Errorf("%w (could not confirm stop: %v)", stopErr, err)
			case running:
				stopErr = fmt.Errorf("%w (session still running)", stopErr)
			default:
				stopErr = nil
			}
		}
		handled = true
	} else if node != "" && a.cluster != nil && node != a.cluster.Self().ID && !a.liveTVRemote() {
		// A locally opened channel has no route tag. Legacy film sources
		// also live only on the full server named by the registry.
		handled = true
		if live || !brokerStopped {
			stopErr = a.stopRegisteredSession(ctx, id, node, viewerID)
			if brokerStopped && errors.Is(stopErr, core.ErrNotFound) {
				stopErr = nil
			}
		}
	} else if a.liveTVRemote() {
		for _, s := range a.placedViewingSessions() {
			if s.ID == id {
				_, stopErr = callLiveTVWorker[any](ctx, a, "owner-stop", liveTVWorkRequest{ID: id})
				handled = true
				break
			}
		}
	}
	if a.livetv != nil && !handled {
		for _, s := range a.livetv.DisplayedSessions() {
			if s.ID == id {
				stopErr = a.livetv.Stop(ctx, id, &core.User{IsOwner: true})
				handled = true
				break
			}
		}
	}
	if !handled {
		// Broker retirement can leave the source on the owner list. The named
		// session still has to stop.
		a.stopLocalSource(id)
	}
	if routed != nil && stopErr == nil {
		a.forgetTune(routed)
	}
	a.publishEvent(
		events.EventPlaybackSessionTerminated,
		events.PlaybackSessionTerminatedPayload{
			SessionID: id,
			PlayID:    id,
			ViewerID:  viewerID,
			Actor:     actor,
			Reason:    reason,
			Message:   message,
		},
		events.WithCorrelation(events.Correlation{
			SessionID: id,
			PlayID:    id,
			ViewerID:  viewerID,
		}),
	)
	return stopErr
}

func (a *App) stopLocalSource(id string) {
	if a.brokerPlayback != nil {
		a.brokerPlayback.Stop(id)
	}
	if a.spikeLibrary != nil {
		a.spikeLibrary.Playback().Stop(id)
	}
	if a.playback != nil {
		a.playback.Stop(id)
	}
	if a.transcoder != nil {
		a.transcoder.Stop(id)
	}
}

func (a *App) stopRegisteredSession(ctx context.Context, id, node string, viewerID int64) error {
	nodes, err := a.cluster.Nodes(ctx)
	if err != nil {
		return err
	}
	for _, n := range nodes {
		if n.ID == node && liveRelayMember(n) && a.autoLiveRelay() {
			_, err := callLiveTVWorker[any](ctx, a, "owner-stop", liveTVWorkRequest{ID: id, ViewerID: viewerID, target: &n})
			return err
		}
	}
	return fmt.Errorf("cannot reach session owner %s", node)
}

// Only stop an untagged source that appears in this server's own Activity
// for the requested viewer. Never forward a private stop to a third server.
func (a *App) stopLocalRegistered(ctx context.Context, id string, viewerID int64) error {
	local := ownerPlayback{Playback: a.playback, app: a}
	for _, ps := range local.localConsoleSessions() {
		if ps.ID != id || ps.UserID != viewerID {
			continue
		}
		if a.livetv.Running(id) {
			return a.livetv.Stop(ctx, id, &core.User{ID: viewerID})
		}
		if a.frontends != nil && a.frontends.broker != nil {
			a.frontends.broker.StopPlayback(ctx, id)
		}
		a.stopLocalSource(id)
		for _, current := range local.localConsoleSessions() {
			if current.ID == id {
				return core.ErrNotAvailable
			}
		}
		return nil
	}
	return core.ErrNotFound
}
