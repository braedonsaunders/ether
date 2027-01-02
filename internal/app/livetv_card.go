package app

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/mediacheck"
	"github.com/braedonsaunders/ether/internal/nodewire/outbound"
)

func (a *App) autoLiveRelay() bool {
	return a.automaticSharing() && a.cfg.Get().LiveTV.NodeID == "" && a.livetv != nil
}

func liveCard(n cluster.Node) bool {
	return n.Caps.LiveTVRelay && n.Caps.Transcode && n.Caps.HardwareEncoderWorking && n.Caps.VideoTranscoding != "off"
}

// hasCard reports whether some server can take new tunes on a card. One that is
// lost or draining takes none, so the others do without it.
func hasCard(nodes []cluster.Node) bool {
	return slices.ContainsFunc(nodes, func(n cluster.Node) bool { return liveRelayMember(n) && !n.Draining && liveCard(n) })
}

// takesLiveTune reports whether n takes a channel that nobody reads yet: a card
// with room, or any server when there is no card. Every server picks among these
// the same way, so two viewers, or a viewer and a recording, meet on one server
// and read one provider line.
func takesLiveTune(nodes []cluster.Node, n cluster.Node) bool {
	if !hasCard(nodes) {
		return true
	}
	return liveCard(n) && !n.Caps.LiveTVEncoderBusy
}

func liveRelayMember(n cluster.Node) bool {
	return n.Live && n.Caps.LiveTVRelay && n.Caps.LiveTVWorker && n.Caps.Roles.FullServer() &&
		n.RemoteCompatible(1) && n.InternalAddress != "" && n.Incarnation != ""
}

func (a *App) livePortReady(n cluster.Node) bool {
	return a.deployment.workerPorts.Ready(n.ID, n.Incarnation, n.InternalAddress)
}
func (a *App) canContactLiveOwner(n cluster.Node) bool {
	return a.deployment.workerPorts.CanContact(n.ID, n.Incarnation, n.InternalAddress)
}
func liveRoute(n cluster.Node) string { return livetv.ViewerRoute(n.ID, n.Incarnation) }

func (a *App) liveSessionRemote(id string) bool {
	if a.liveTVRemote() {
		return true
	}
	tag := livetv.SessionRoute(id)
	return tag != "" && a != nil && (a.playStore() != nil || a.autoLiveRelay()) && tag != liveRoute(a.cluster.Self())
}

// New work chooses a node. Every later request follows the session even
// when the worker fills, starts draining or loses hardware acceleration.
func (a *App) viewerTransport(ctx context.Context, id string, target *cluster.Node, existing bool) (*url.URL, *outbound.Transport, error) {
	tag := livetv.SessionRoute(id)
	if target == nil && (tag == "" || a.playStore() == nil && !a.autoLiveRelay()) {
		return a.liveTVTransport(ctx, existing)
	}
	guard := a.deployment.getGuard()
	if guard == nil {
		return nil, nil, core.ErrNotAvailable
	}
	if target != nil {
		return a.privateTransport(ctx, guard, *target, false)
	}
	// A piece, or a question one waits for, also has the server's certificate
	// checked against the members kept from before.
	piece := mediacheck.Marked(ctx) || ctx.Value(runningLiveTV{}) != nil
	if piece {
		ctx = forRunningLiveTV(ctx)
	}
	selectWorker := func(nodes []cluster.Node) *cluster.Node {
		for _, n := range nodes {
			if liveRelayMember(n) && liveRoute(n) == tag {
				return &n
			}
		}
		return nil
	}
	worker := selectWorker(a.membersForLiveTV(ctx).nodes)
	if worker == nil {
		nodes, err := a.cluster.Nodes(ctx)
		if err != nil {
			return nil, nil, err
		}
		worker = selectWorker(nodes)
	}
	if worker == nil {
		return nil, nil, core.ErrNotAvailable
	}
	return a.privateTransport(ctx, guard, *worker, piece)
}

// Full servers accept viewer calls and generation-checked recording stops.
// General administration and guide calls remain on dedicated nodes.
func viewerOperation(path string) bool {
	switch path {
	case "control/remove-recording", "control/stop-recording", "control/release-line", "control/owner-stop", "control/replaced", "control/tune", "control/tune-direct", "control/allowed-session", "control/encoded", "control/window",
		"control/running", "control/stop", "control/session", "control/sessions", "control/touch",
		"media/grant", "media/playlist", "media/segment", "media/resource", "media/dash", "media/dash-part", "media/http", "media/broker":
		return true
	}
	return strings.HasPrefix(path, "recording/")
}

// Some playback choices have no public JSON representation. Preserve them
// on the private hop without exposing them on frontend endpoints.
type liveTuneOptions struct {
	Screen                                              core.ScreenSize
	Override                                            core.OwnerPlaybackCaps
	DVForced, Forced                                    bool
	Pressed                                             time.Time
	Recovery, Browser                                   bool
	MaxHeightSource, Attempt                            string
	DeviceHeight, QualityHeight, QualityBitrate, Upload int
	Captured                                            bool
}

func (in *liveTVWorkRequest) prepareTune(ctx context.Context, a *App) {
	c := &in.Caps
	if c.Remote {
		if limit, budget := a.remoteUploadCap(ctx, in.Session, *c, true, c.MaxBitrateKbps, 0); budget && limit > 0 && (c.MaxBitrateKbps == 0 || limit < c.MaxBitrateKbps) {
			c.MaxBitrateKbps, c.UploadBudgetCapKbps = limit, limit
		}
	}
	in.Choices = &liveTuneOptions{Screen: c.Screen, Override: c.OwnerPlayback, DVForced: c.DVProfilesForced, Forced: c.ForcedOverrideApplied, Pressed: core.Pressed(ctx, time.Now()), Recovery: c.LiveRecoveryEncode, Browser: c.NativeBrowserLiveHLS,
		MaxHeightSource: c.MaxHeightSource, Attempt: c.ClientAttemptID, DeviceHeight: c.DeviceMaxHeight, Captured: c.DeviceMaxHeightCaptured,
		QualityHeight: c.QualityRuleMaxHeight, QualityBitrate: c.QualityRuleMaxBitrateKbps, Upload: c.UploadBudgetCapKbps}
}

func (in *liveTVWorkRequest) restoreTune(ctx context.Context) context.Context {
	if o := in.Choices; o != nil {
		c := &in.Caps
		c.Screen, c.OwnerPlayback, c.DVProfilesForced, c.ForcedOverrideApplied = o.Screen, o.Override, o.DVForced, o.Forced
		c.LiveRecoveryEncode, c.NativeBrowserLiveHLS = o.Recovery, o.Browser
		c.MaxHeightSource, c.ClientAttemptID = o.MaxHeightSource, o.Attempt
		c.DeviceMaxHeight, c.DeviceMaxHeightCaptured = o.DeviceHeight, o.Captured
		c.QualityRuleMaxHeight, c.QualityRuleMaxBitrateKbps, c.UploadBudgetCapKbps = o.QualityHeight, o.QualityBitrate, o.Upload
		ctx = core.WithPressed(ctx, o.Pressed)
	}
	in.Caps.DeferLivePlaylist = in.DeferPlaylist
	return ctx
}

var errLiveDeclined = errors.New("live tune not admitted")

// errLiveReleased is a server that has given Live TV up. It ended everything it
// read first, so what it ran goes on elsewhere at once.
var errLiveReleased = fmt.Errorf("%w: the server gave Live TV up", core.ErrNotAvailable)

func (a *App) admitCardTune(ctx context.Context, in liveTVWorkRequest) bool {
	if a.nodeDraining() || !a.autoLiveRelay() || !a.cfg.Get().LiveTV.AppsOffered() {
		return false
	}
	if in.RecordingOnly {
		return in.WaitForInput || a.livetv.RecordingReady(in.ID)
	}
	if in.ShareOnly {
		return a.livetv.KeepsLiveInput(ctx, in.ID)
	}
	if kept := a.members.Load(); kept != nil && !hasCard(kept.nodes) {
		return true
	}
	return a.localHardwareEncoderWorking() && !a.transcoder.VideoEncoderBusy("")
}

// Choose before opening a provider line. Probing and recovery can turn an
// apparent copy into a conversion, and a steady broadcast has its own encoder.
// Keep the whole tune on one worker so that its line and timeline stay together.
func (a *App) selectLiveTune(ctx context.Context, viewer *core.User, id string, direct *frontend.DirectLiveTarget, caps core.ClientCaps, session string) (context.Context, frontend.LiveTVSessionInfo, error, bool) {
	var empty frontend.LiveTVSessionInfo
	if !a.autoLiveRelay() || viewer == nil || !a.liveTVWorkAllowed() {
		return ctx, empty, nil, false
	}
	retry, reopening := ctx.Value(liveRetryKey{}).(liveRetry)
	// A second press can arrive after the other server has left membership.
	// Keep the local admission callback until the previous play is gone.
	if !reopening {
		a.livePlays.Range(func(_, _ any) bool {
			ctx = livetv.WithViewerRoute(ctx, "", false, func(_ context.Context, user int64, c core.ClientCaps, pressed time.Time) {
				a.forgetPrevious(user, c, pressed)
			})
			return false
		})
	}
	kept := a.members.Load()
	if kept == nil || len(kept.nodes) < 2 {
		return ctx, empty, nil, false
	}
	self := a.cluster.Self()
	nodes, err := a.cluster.Nodes(ctx)
	if err != nil {
		return ctx, empty, nil, false
	}
	if a.deployment.getGuard() == nil || a.privateProtocol() == 0 {
		return ctx, empty, nil, false
	}
	var recorder string
	var reserved bool
	if id != "" && a.placeRecordings(nodes) {
		recorder, reserved = a.livetv.RecordingRoute(ctx, id)
	}
	busy := &core.RecordingHoldsError{Holds: core.RecordingLine, Cause: livetv.ErrProviderBusy}
	if reserved && recorder == "" {
		return ctx, empty, busy, true
	}
	var homes, sharing, draining []cluster.Node
	channel := livetv.ViewerRoute("channel", id)
	var account string
	if id != "" && slices.ContainsFunc(nodes, func(n cluster.Node) bool { return len(n.Caps.LiveTVInputs) > 0 }) {
		account = a.livetv.SingleLineHint(ctx, id)
	}
	for _, n := range nodes {
		if !liveRelayMember(n) || reopening && liveRoute(n) == retry.skip || !n.Draining && n.LastSeenAge(time.Now()) >= 10*time.Second {
			continue
		}
		if reserved && (n.Caps.LiveTVRecorder != recorder || n.Draining) {
			continue
		}
		if n.Draining {
			if n.ID != self.ID && account != "" && slices.Contains(n.Caps.LiveTVInputs, account) {
				draining = append(draining, n)
			}
			continue
		}
		if n.ID != self.ID && !a.livePortReady(n) {
			continue
		}
		if recorder != "" && n.Caps.LiveTVRecorder == recorder {
			sharing = append([]cluster.Node{n}, sharing...)
		} else if id != "" && (slices.Contains(n.Caps.LiveTVInputs, channel) || account != "" && slices.Contains(n.Caps.LiveTVInputs, account)) {
			sharing = append(sharing, n)
		} else if takesLiveTune(nodes, n) {
			homes = append(homes, n)
		}
	}
	if len(homes) == 0 && len(sharing) == 0 && len(draining) == 0 {
		if reserved {
			return ctx, empty, busy, true
		}
		return ctx, empty, nil, false
	}
	local := livetv.WithViewerRoute(ctx, liveRoute(self), false, a.endPreviousLive)
	if recorder == "" && a.livetv.KeepsLiveInput(ctx, id) {
		return local, empty, nil, false
	}
	// Rendezvous hashing gives each channel a stable first server.
	key := id
	if direct != nil {
		key = direct.ItemID
	}
	slices.SortFunc(homes, func(x, y cluster.Node) int {
		return strings.Compare(livetv.ViewerRoute(key, x.ID), livetv.ViewerRoute(key, y.ID))
	})
	in := liveTVWorkFor(ctx, viewer)
	in.ID, in.Direct, in.Caps, in.Session = id, direct, liveTVClientCaps(caps), session
	in.DeferPlaylist = caps.DeferLivePlaylist
	in.Continue = retry.position
	in.AdmissionID = caps.LiveAdmissionID
	method := "tune"
	if direct != nil {
		method = "tune-direct"
	}
	// A draining server cannot start B. Only the device using its sole
	// line may release A before the new server opens B.
	for _, n := range draining {
		in.target = &n
		if in.Choices == nil {
			in.prepareTune(ctx, a)
		}
		_, _ = callLiveTVWorker[any](ctx, a, "release-line", in)
	}
	// Check a running input before a free server. Even another one may
	// already be recording on this provider's last line.
	for i, n := range append(sharing, homes...) {
		in.RecordingOnly = recorder != "" && n.Caps.LiveTVRecorder == recorder
		in.WaitForInput = in.RecordingOnly && reserved
		in.ShareOnly = i < len(sharing) && !takesLiveTune(nodes, n)
		if n.ID == self.ID {
			if a.admitCardTune(ctx, in) {
				if in.WaitForInput {
					if err := a.livetv.WaitForRecording(ctx, id); err != nil {
						return ctx, empty, err, true
					}
				}
				return local, empty, nil, false
			}
			continue
		}
		if in.Choices == nil {
			in.prepareTune(ctx, a)
		}
		in.target = &n
		info, err := callLiveTVWorker[frontend.LiveTVSessionInfo](ctx, a, method, in)
		if ctx.Err() != nil {
			return ctx, empty, ctx.Err(), true
		}
		if errors.Is(err, errLiveDeclined) || errors.Is(err, frontend.ErrTranscodeCapacity) {
			continue
		}
		if err == nil && !reopening && !a.playStore().Enabled() {
			if !in.Handover {
				a.forgetPrevious(in.ViewerID, in.Caps, in.Choices.Pressed)
			}
			a.rememberTune(in, info)
		}
		return ctx, info, err, true
	}
	if reserved {
		return ctx, empty, busy, true
	}
	return local, empty, nil, false
}

// Numeric Plex subscriptions are looked up in the authenticated viewer's
// session list. Include routed viewers before the next heartbeat counts them.
func (a *App) routedLiveSessions(ctx context.Context, u *core.User, local []frontend.LiveTVSessionInfo) []frontend.LiveTVSessionInfo {
	list := a.workerLiveSessions(ctx, u, local)
	for i := range list {
		if p := a.publicPlay(list[i].ID); p != nil {
			list[i].ID, list[i].SubscriptionID = p.id, p.subscription
		}
	}
	return list
}

func (a *App) workerLiveSessions(ctx context.Context, u *core.User, local []frontend.LiveTVSessionInfo) []frontend.LiveTVSessionInfo {
	if !a.autoLiveRelay() || a.deployment.getGuard() == nil || u == nil {
		return local
	}
	kept := a.members.Load()
	if kept == nil {
		return local
	}
	self := a.cluster.Self().ID
	in := liveTVWorkFor(ctx, u)
	for _, node := range kept.nodes {
		if node.ID == self || !liveRelayMember(node) || !a.canContactLiveOwner(node) {
			continue
		}
		in.target = &node
		sessions, _ := callLiveTVWorker[[]frontend.LiveTVSessionInfo](ctx, a, "sessions", in)
		for _, ss := range sessions {
			if livetv.SessionRoute(ss.ID) == liveRoute(node) {
				local = append(local, ss)
			}
		}
	}
	return local
}

// releaseAwayLine asks the other servers to end what this device watches there on a
// line of account, which this server found full. They are asked at once: one that
// has just died holds up no channel change.
func (a *App) releaseAwayLine(ctx context.Context, user int64, caps core.ClientCaps, account string, pressed time.Time) bool {
	kept := a.members.Load()
	if kept == nil || a.cluster == nil {
		return false
	}
	ctx, done := context.WithTimeout(ctx, 2*time.Second)
	defer done()
	self := a.cluster.Self().ID
	answers := make(chan bool, len(kept.nodes))
	asked := 0
	for _, n := range kept.nodes {
		if n.ID == self || !liveRelayMember(n) || !a.canContactLiveOwner(n) {
			continue
		}
		asked++
		go func() {
			released, _ := callLiveTVWorker[bool](ctx, a, "release-line", liveTVWorkRequest{ViewerID: user, Caps: caps, Line: account, Choices: &liveTuneOptions{Pressed: pressed}, target: &n})
			answers <- released
		}()
	}
	for range asked {
		if <-answers {
			return true
		}
	}
	return false
}

// Called after local admission commits, including on a newly returned card.
// The previous tune may predate the private listener and have an ordinary UUID.
func (a *App) endPreviousLive(ctx context.Context, user int64, caps core.ClientCaps, pressed time.Time) {
	a.forgetPrevious(user, caps, pressed)
	kept := a.members.Load()
	if a.playback == nil || kept == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	for _, old := range a.playback.RemoteSessions(ctx) {
		if old.UserID != user || old.ClientID != caps.ClientID {
			continue
		}
		for _, n := range kept.nodes {
			if n.ID == old.Node && liveRelayMember(n) {
				_, _ = callLiveTVWorker[any](ctx, a, "replaced", liveTVWorkRequest{ID: old.ID, ViewerID: user, Caps: caps, Choices: &liveTuneOptions{Pressed: pressed}, target: &n})
				break
			}
		}
	}
}
