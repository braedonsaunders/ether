package app

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/mediacheck"
	"github.com/braedonsaunders/ether/internal/nodewire"
	"github.com/braedonsaunders/ether/internal/nodewire/outbound"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/streamgrant"
)

const liveTVWorkerPath = "/private/live-tv/"
const liveTVRequestHeader = "Ether-Live-TV-Request"
const liveTVPublicPathHeader = "Ether-Live-TV-Public-Path"
const liveTVErrorHeader = "Ether-Live-TV-Error"

// liveReleasedHeader marks the answer of a server that has given Live TV up.
const liveReleasedHeader = "Ether-Live-TV-Released"

// The serving node authenticates the client before making this call. The
// worker reloads the viewer by ID and applies the current household policy.
type liveTVWorkRequest struct {
	OwnerRemoval bool                 `json:",omitempty"`
	Retention    *dvr.RetentionPolicy `json:",omitempty"`
	// The authenticated viewer stays local for failure history.
	viewer          *core.User
	recordAdmission bool
	target          *cluster.Node
	Continue        livetv.Continuation
	AdmissionID     string           `json:",omitempty"`
	WaitForInput    bool             `json:",omitempty"`
	Generation      string           `json:",omitempty"`
	RecordingOnly   bool             `json:",omitempty"`
	ShareOnly       bool             `json:",omitempty"`
	Choices         *liveTuneOptions `json:",omitempty"`
	ViewerID        int64
	Delegated       bool
	Surface         string
	ID              string
	Session         string
	Caps            core.ClientCaps
	PIN             core.LivePIN
	PINDevice       string
	Handover        bool
	Moved           bool `json:",omitempty"` // a Stop of a play another server has
	AudioShaping    *core.LiveAudioShapingReport
	VelaPlayback    *core.VelaLivePlayback `json:",omitempty"`
	DeferPlaylist   bool
	Local           bool
	CatchUp         frontend.CatchUpRequest
	Access          frontend.SessionAccess
	Offset          time.Duration
	Recording       frontend.LiveRecordingOptions
	Series          bool
	Direct          *frontend.DirectLiveTarget
	Quality         frontend.LiveTVPlaybackQuality
	// Waiting: somebody waits for this guide.
	Waiting bool `json:",omitempty"`
	// Line: the provider account "release-line" is about, if not that of ID.
	Line string `json:",omitempty"`
}

func liveTVWorkFor(ctx context.Context, viewer *core.User) liveTVWorkRequest {
	pin := core.RequestedLivePIN(ctx)
	req := liveTVWorkRequest{
		viewer: viewer, Surface: core.LiveApp(ctx), PIN: pin, PINDevice: pin.Device,
		Handover: core.LiveHandover(ctx), Local: frontend.LocalPlayback(ctx), AudioShaping: core.LiveAudioShaping(ctx),
	}
	if playback, ok := core.ObservedVelaLivePlayback(ctx); ok {
		req.VelaPlayback = &playback
	}
	if viewer != nil {
		req.ViewerID, req.Delegated = viewer.ID, viewer.Delegated
	}
	return req
}

// liveTVRemote reports that Live TV requests on this node go to the dedicated
// Live TV node. A full server serving Live TV in its place keeps them local.
func (a *App) liveTVRemote() bool {
	return a != nil && a.cfg != nil && a.clustered() &&
		!a.cfg.Get().Server.NodeRoles.Has(config.RoleLiveTV) && a.cfg.Get().LiveTV.NodeID != "" &&
		!a.liveTVServedHere()
}

func findLiveTVWorker(nodes []cluster.Node, id string, existing bool) (cluster.Node, bool) {
	for _, n := range nodes {
		if n.ID == id && n.Live && (!n.Draining || existing) && n.Caps.Roles.Has(config.RoleLiveTV) &&
			n.Caps.LiveTVWorker && n.ProtocolVersion != 0 && n.InternalAddress != "" {
			return n, true
		}
	}
	return cluster.Node{}, false
}

type liveTVRefreshResult struct {
	ID       string
	Channels int
}

func (a *App) refreshLiveTVGuide(ctx context.Context) error {
	if a.liveTVRemote() {
		_, err := callLiveTVWorker[any](ctx, a, "refresh-guide", liveTVWorkRequest{})
		return err
	}
	return a.livetv.RefreshGuide(ctx)
}

func (a *App) refreshLiveTVSource(ctx context.Context, id string) (liveTVRefreshResult, error) {
	if a.liveTVRemote() {
		return callLiveTVWorker[liveTVRefreshResult](ctx, a, "refresh-source", liveTVWorkRequest{ID: id})
	}
	src, err := a.livetv.RefreshSource(ctx, id)
	return liveTVRefreshResult{ID: src.ID, Channels: src.ChannelCount}, err
}

func (a *App) refreshLiveTVVOD(ctx context.Context, id string) error {
	if a.liveTVRemote() {
		_, err := callLiveTVWorker[any](ctx, a, "refresh-vod", liveTVWorkRequest{ID: id})
		return err
	}
	return a.livetv.RefreshVOD(ctx, id)
}

func (a *App) liveTVTransport(ctx context.Context, existing bool) (*url.URL, *outbound.Transport, error) {
	guard := a.deployment.getGuard()
	if guard == nil {
		return nil, nil, core.ErrNotAvailable
	}
	piece := existing && mediacheck.Marked(ctx)
	if piece {
		ctx = forRunningLiveTV(ctx)
	}
	cfg := a.cfg.Get()
	node, ok := findLiveTVWorker(a.membersForLiveTV(ctx).nodes, cfg.LiveTV.NodeID, existing)
	if !ok {
		nodes, err := a.cluster.Nodes(ctx)
		if err != nil {
			return nil, nil, core.ErrNotAvailable
		}
		if node, ok = findLiveTVWorker(nodes, cfg.LiveTV.NodeID, existing); !ok {
			return nil, nil, core.ErrNotAvailable
		}
	}
	return a.privateTransport(ctx, guard, node, piece)
}

// privateTransport goes to another server over the private line. For a running channel
// (forRunningLiveTV) that server may be a member from before an outage.
func (a *App) privateTransport(ctx context.Context, guard *nodewire.Guard, node cluster.Node, running bool) (*url.URL, *outbound.Transport, error) {
	endpoint, err := url.Parse(node.InternalAddress)
	if err != nil {
		return nil, nil, core.ErrNotAvailable
	}
	peer := nodewire.Identity{Cluster: a.cfg.Get().Server.MachineIdentifier, NodeID: node.ID, Boot: node.Incarnation}
	hostname := endpoint.Hostname()
	tc, err := guard.ClientTLS(peer, hostname)
	if err != nil {
		return nil, nil, core.ErrNotAvailable
	}
	check := func(ctx context.Context, state tls.ConnectionState) error {
		if running {
			ctx = forRunningLiveTV(ctx)
		}
		return guard.RecheckServer(ctx, state, peer, hostname)
	}
	if running {
		tc.VerifyConnection = func(state tls.ConnectionState) error { return check(ctx, state) }
	}
	timeout := 5 * time.Second
	if node.Caps.LiveTVRelay && node.Caps.Roles.FullServer() {
		timeout = peerConnectLimit
	}
	tr, err := outbound.New(node.InternalAddress, tc, timeout, check)
	if err != nil {
		return nil, nil, core.ErrNotAvailable
	}
	// The caller owns the operation lifetime. The transport still bounds
	// private connection establishment and TLS admission.
	tr.ResponseHeaderTimeout(0)
	return endpoint, tr, nil
}

var liveTVWorkErrors = map[string]error{
	"unavailable":           core.ErrNotAvailable,
	"forbidden":             core.ErrUnauthorized,
	"missing":               core.ErrNotFound,
	"cancelled":             context.Canceled,
	"preparation_pending":   core.ErrPrepareSlow,
	"stream_limit":          core.ErrStreamLimit,
	"video_transcoding_off": core.ErrVideoTranscodingDisabled,
	"pin-setup":             core.ErrLivePINSetup,
	"pin-required":          core.ErrLivePINRequired,
	"pin-incorrect":         core.ErrLivePINIncorrect,
	"catch-up-range":        frontend.ErrInvalidCatchUpRange,
	"dvr-file-unavailable":  livetv.ErrDVRFileUnavailableHere,
	"dvr-off":               frontend.ErrLiveRecordingOff,
	"dvr-denied":            frontend.ErrLiveRecordingNotAllowed,
	"dvr-busy":              frontend.ErrLiveRecordingBusy,
	"dvr-elsewhere":         frontend.ErrLiveRecordingElsewhere,
	"dvr-invalid":           frontend.ErrLiveRecordingInvalid,
	"provider-busy":         livetv.ErrProviderBusy,
	"programme-ended":       frontend.ErrLiveProgrammeEnded,
}

type liveTVWorkFailure struct {
	Code, Stage string
	Status      int
	Retry       time.Duration
	Archive     *frontend.CatchUpError
	Message     string
	Lines       *core.ProviderConnectionCapError // without its cause
}

func liveTVFailure(err error) *liveTVWorkFailure {
	if err == nil {
		return nil
	}
	var recording *core.RecordingHoldsError
	if errors.As(err, &recording) {
		return &liveTVWorkFailure{Code: "recording-holds", Stage: string(recording.Holds)}
	}
	var dash *livetv.VirtualDASHError
	if errors.As(err, &dash) {
		return &liveTVWorkFailure{Code: "virtual-dash", Message: dash.Message}
	}
	var preparing *core.PreparingError
	if errors.As(err, &preparing) {
		return &liveTVWorkFailure{Code: "preparing", Retry: preparing.RetryAfter}
	}
	var tune *livetv.TuneError
	if errors.As(err, &tune) && (tune.UpstreamStatus != 0 || tune.Code == "no_current_programme" || tune.Code == "programme_could_not_start") {
		return &liveTVWorkFailure{Code: tune.Code, Stage: tune.Stage, Status: tune.UpstreamStatus, Retry: tune.RetryAfter}
	}
	var lines *core.ProviderConnectionCapError
	if errors.As(err, &lines) {
		said := *lines
		said.Cause = nil
		return &liveTVWorkFailure{Code: "provider-busy", Lines: &said}
	}
	for code, sentinel := range liveTVWorkErrors {
		if errors.Is(err, sentinel) {
			return &liveTVWorkFailure{Code: code}
		}
	}
	if frontend.VideoEncoderCapacityMessage(err) != "" {
		return &liveTVWorkFailure{Code: frontend.PlaybackCapacityCode, Retry: 5 * time.Second}
	}
	var archive *frontend.CatchUpError
	if errors.As(err, &archive) {
		return &liveTVWorkFailure{Archive: archive}
	}
	d := livetv.Diagnose("playback", err)
	return &liveTVWorkFailure{Code: d.Code, Stage: d.Stage, Status: d.UpstreamStatus, Retry: d.RetryAfter}
}

func (f *liveTVWorkFailure) err() error {
	if f == nil {
		return nil
	}
	if f.Archive != nil {
		return f.Archive
	}
	if f.Lines != nil {
		said := *f.Lines
		said.Cause = livetv.ErrProviderBusy
		return &said
	}
	switch f.Code {
	case "live_tv_worker_unavailable":
		return livetv.WorkerUnavailable()
	case "recording-holds":
		return &core.RecordingHoldsError{Holds: core.RecordingPlace(f.Stage), Cause: livetv.ErrProviderBusy}
	case "virtual-dash":
		return &livetv.VirtualDASHError{Err: core.ErrNotAvailable, Message: f.Message}
	case "preparing":
		return &core.PreparingError{Err: core.ErrNotAvailable, RetryAfter: f.Retry}
	case frontend.PlaybackCapacityCode:
		return &frontend.TranscodeCapacityError{RetryAfter: f.Retry}
	}
	if err := liveTVWorkErrors[f.Code]; err != nil {
		return err
	}
	return &livetv.TuneError{Code: f.Code, Stage: f.Stage, UpstreamStatus: f.Status, RetryAfter: f.Retry}
}

func sendLiveTVWorker[T any](ctx context.Context, a *App, method string, input liveTVWorkRequest) (out T, err error) {
	existing := method != "tune" && method != "tune-direct" && method != "tune-preview" && method != "catch-up" && method != "allowed-channel"
	unavailable := func(cause error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if method == "owner-stop" || method == "running" {
			return fmt.Errorf("%w: %w", livetv.WorkerUnavailable(), cause)
		}
		return livetv.WorkerUnavailable()
	}
	var observed bool
	defer func() {
		if err != nil && !observed && !errors.Is(err, errLiveDeclined) {
			a.recordPlacedLiveTVFailure(ctx, method, input, err)
		}
	}()
	id := input.ID
	if method == "allowed-session" {
		id = input.Session
	}
	endpoint, tr, err := a.viewerTransport(ctx, id, input.target, existing)
	if err != nil {
		if input.target != nil {
			return out, errLiveDeclined
		}
		return out, unavailable(err)
	}
	defer tr.CloseIdleConnections()
	body, err := json.Marshal(input)
	if err != nil {
		return out, unavailable(err)
	}
	endpoint.Path = liveTVWorkerPath + "control/" + method
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return out, unavailable(err)
	}
	// A failed connection can go elsewhere. After dispatch a lost reply
	// is ambiguous, so never start a competing provider request.
	var connected atomic.Bool
	var admission *time.Timer
	if input.target != nil {
		// Include writing the request in the admission budget. A worker can
		// hang between the TLS handshake and reading the request body.
		sending, cancel := context.WithCancel(ctx)
		defer cancel()
		budget := 2 * time.Second
		if method == "release-line" || method == "replaced" {
			budget = time.Second
		}
		admission = time.AfterFunc(budget, cancel)
		if existing {
			defer admission.Stop()
		}
		tr.ResponseHeaderTimeout(time.Second)
		req = req.WithContext(httptrace.WithClientTrace(sending, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }}))
	}
	resp, err := tr.RoundTrip(req)
	if admission != nil && !existing {
		admission.Stop()
	}
	if err != nil {
		if n := input.target; n != nil && !existing && ctx.Err() == nil {
			a.deployment.workerPorts.Failed(n.ID, n.Incarnation, n.InternalAddress)
		}
		if input.target != nil && !connected.Load() {
			return out, errLiveDeclined
		}
		return out, unavailable(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get(liveReleasedHeader) != "" {
		return out, errLiveReleased
	}
	if input.target != nil && resp.StatusCode == http.StatusServiceUnavailable {
		return out, errLiveDeclined
	}
	if resp.StatusCode != http.StatusOK {
		return out, unavailable(fmt.Errorf("worker returned HTTP %d", resp.StatusCode))
	}
	var result struct {
		Value    T
		Error    *liveTVWorkFailure
		Observed bool
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return out, unavailable(err)
	}
	observed = result.Observed
	return result.Value, result.Error.err()
}

func (a *App) recordPlacedLiveTVFailure(ctx context.Context, method string, input liveTVWorkRequest, err error) {
	if a.livetv == nil || input.viewer == nil || errors.Is(err, context.Canceled) ||
		errors.Is(err, core.ErrUnauthorized) || core.LivePINCode(err) != "" ||
		errors.Is(err, core.ErrPreparing) || errors.Is(err, core.ErrPrepareSlow) {
		return
	}
	caps := input.Caps
	if caps.Protocol == "" {
		caps.Protocol = core.Protocol(input.Surface)
	}
	switch method {
	case "tune", "allowed-channel":
		if method == "tune" || input.recordAdmission {
			a.livetv.RecordTunePlaybackFailure(ctx, input.viewer, caps, input.ID, "", err)
		}
	case "tune-direct", "tune-preview":
		if input.Direct != nil {
			a.livetv.RecordTunePlaybackFailure(ctx, input.viewer, caps, input.Direct.ItemID, input.Direct.Title, err)
		}
	case "catch-up":
		a.livetv.RecordCatchUpPlaybackFailure(ctx, input.viewer, caps, "", err)
	}
}

func (a *App) receiveLiveTVWorker(w http.ResponseWriter, r *http.Request, peer nodewire.Identity) {
	path := strings.TrimPrefix(r.URL.Path, liveTVWorkerPath)
	member, err := a.privateMember(r.Context(), peer)
	sourceRead := member.Caps.Roles.Has(config.RoleSource) && strings.HasPrefix(path, "vod/")
	if err != nil || (!member.ServerEligible() && !sourceRead) {
		http.Error(w, "Access denied", http.StatusForbidden)
		return
	}
	// What asks about something this server ran is told that it has ended.
	if a.liveTVReleased.Load() && (strings.HasPrefix(path, "media/") || path == "control/running") {
		w.Header().Set(liveReleasedHeader, "1")
		http.Error(w, "Live TV is unavailable", http.StatusServiceUnavailable)
		return
	}
	wanted, dedicated := a.liveTVWanted()
	if !wanted || !a.liveTVWorkAllowed() || a.livetv == nil ||
		!dedicated && (!a.autoLiveRelay() || !viewerOperation(path) || !member.Caps.Roles.FullServer()) {
		http.Error(w, "Live TV is unavailable", http.StatusServiceUnavailable)
		return
	}
	requests := a.liveTVRequests.Load()
	if requests == nil {
		http.Error(w, "Live TV is unavailable", http.StatusServiceUnavailable)
		return
	}
	ctx, done, admitted := requests.Enter(r.Context())
	if !admitted {
		http.Error(w, "Live TV is unavailable", http.StatusServiceUnavailable)
		return
	}
	defer done()
	stopWrite := context.AfterFunc(ctx, func() {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now())
	})
	defer stopWrite()
	r = r.WithContext(ctx)
	if publicPath := r.Header.Get(liveTVPublicPathHeader); publicPath != "" {
		// Playlist rewriting uses the original client-facing path. Keep
		// URL.Path private for routing this authenticated worker request.
		r.RequestURI = publicPath
	}
	switch {
	case strings.HasPrefix(path, "control/") && r.Method == http.MethodPost:
		var input liveTVWorkRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10)).Decode(&input); err != nil {
			http.Error(w, "Invalid Live TV request", http.StatusBadRequest)
			return
		}
		if tag := livetv.SessionRoute(input.ID); !dedicated && path == "control/owner-stop" && (tag == "" && input.ViewerID <= 0 || tag != "" && tag != liveRoute(a.cluster.Self())) {
			http.Error(w, "Invalid Live TV session", http.StatusBadRequest)
			return
		}
		if !dedicated && (path == "control/tune" || path == "control/tune-direct") {
			if !a.admitCardTune(r.Context(), input) {
				http.Error(w, "Live TV is unavailable", http.StatusServiceUnavailable)
				return
			}
			// Acknowledge admission before opening any input. Only the
			// headers are on the short deadline. The provider keeps its own.
			w.Header().Set("Content-Type", "application/json")
			if err := http.NewResponseController(w).Flush(); err != nil {
				return
			}
			r = r.WithContext(livetv.WithViewerRoute(r.Context(), liveRoute(a.cluster.Self()), true, a.endPreviousLive))
		}
		ctx, observed := livetv.WithPlaybackFailureObservation(r.Context())
		value, err := a.liveTVControl(ctx, strings.TrimPrefix(path, "control/"), input)
		w.Header().Set("Content-Type", "application/json")
		writeErr := json.NewEncoder(w).Encode(struct {
			Value    any
			Error    *liveTVWorkFailure
			Observed bool
		}{value, liveTVFailure(err), observed()})
		// The caller cannot stop a successful tune whose session ID never
		// reached it. Release it here if the response was abandoned.
		if err == nil && (writeErr != nil || r.Context().Err() != nil) {
			if info, ok := value.(frontend.LiveTVSessionInfo); ok && info.ID != "" {
				if strings.HasPrefix(path, "control/tune") {
					_ = a.livetv.Stop(context.WithoutCancel(r.Context()), info.ID, &core.User{ID: input.ViewerID})
				}
			} else if info, ok := value.(frontend.CatchUpInfo); ok && info.ID != "" && path == "control/catch-up" {
				_ = a.livetv.Stop(context.WithoutCancel(r.Context()), info.ID, &core.User{ID: input.ViewerID})
			}
		}
	case path == "vod/search" && r.Method == http.MethodPost:
		a.servePlacedVODSearch(w, r)
	case path == "vod/media" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		a.servePlacedVOD(w, r)
	case strings.HasPrefix(path, "recording/") && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		a.servePlacedRecording(w, r, strings.TrimPrefix(path, "recording/"))
	case strings.HasPrefix(path, "owner/livetv/"):
		http.StripPrefix(liveTVWorkerPath+"owner/livetv", a.liveTVOwnerHandler).ServeHTTP(w, r)
	case strings.HasPrefix(path, "owner/onair/"):
		http.StripPrefix(liveTVWorkerPath+"owner/onair", a.liveTVOnAirHandler).ServeHTTP(w, r)
	case strings.HasPrefix(path, "media/") && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		a.receiveLiveTVMedia(w, r, strings.TrimPrefix(path, "media/"))
	default:
		http.NotFound(w, r)
	}
}

func (a *App) liveTVViewer(ctx context.Context, id int64, delegated bool) (*core.User, error) {
	if id <= 0 {
		return nil, core.ErrUnauthorized
	}
	viewer, err := a.users.ActiveUser(ctx, id)
	if err != nil {
		return nil, err
	}
	if viewer == nil {
		return nil, core.ErrUnauthorized
	}
	u := *viewer
	if delegated {
		u.Delegated, u.IsOwner = true, false
	}
	return a.safety.UserPolicy(&u), nil
}

func (a *App) liveTVControl(ctx context.Context, method string, in liveTVWorkRequest) (any, error) {
	l := sessionLive{worker: true, service: a.livetv, app: a, cached: a.catalog.CachedGet}
	h := a.livetv.Frontend()
	ctx = in.tuneContext(ctx)
	in.Caps.LiveAdmissionID = in.AdmissionID
	switch method {
	case "plugin-import":
		if a.pluginsRT == nil || a.pluginsRT.mgr == nil {
			return nil, core.ErrNotAvailable
		}
		rec, err := a.pluginsRT.mgr.Get(ctx, in.ID)
		if err != nil {
			return nil, err
		}
		return nil, a.ensurePluginLiveSource(ctx, rec)
	case "refresh-guide":
		return nil, a.livetv.RefreshGuide(ctx)
	case "refresh-source":
		src, err := a.livetv.RefreshSource(ctx, in.ID)
		return liveTVRefreshResult{ID: src.ID, Channels: src.ChannelCount}, err
	case "refresh-vod":
		return nil, a.livetv.RefreshVOD(ctx, in.ID)
	case "prune":
		return a.livetv.Prune(ctx)
	case "guide":
		if !in.Waiting {
			ctx = livetv.ForBackgroundGuide(ctx)
		}
		return a.livetv.PlacedGuide(ctx, in.ID)
	case "viewing":
		return h.ViewingSessions(), nil
	case "window":
		return l.LiveWindow(ctx, in.ID)
	case "encoded":
		return l.LiveVideoEncoded(in.ID)
	case "running":
		return l.Running(in.ID), nil
	case "remove-recording":
		return true, a.livetv.RemoveHeldRecording(ctx, in.ID, in.OwnerRemoval, in.Retention)
	case "stop-recording":
		return a.livetv.StopHeldRecording(in.ID, in.Generation), nil
	case "owner-stop":
		if in.ViewerID > 0 && livetv.SessionRoute(in.ID) == "" {
			return nil, a.stopLocalRegistered(ctx, in.ID, in.ViewerID)
		}
		return nil, h.Stop(ctx, in.ID, &core.User{IsOwner: true})
	case "activity":
		h.NoteClientActivity()
		return nil, nil
	}
	u, err := a.liveTVViewer(ctx, in.ViewerID, in.Delegated)
	if err != nil {
		return nil, err
	}
	switch method {
	case "allowed-channel":
		return nil, l.Allowed(ctx, u, in.ID)
	case "allowed-session":
		return nil, l.AllowedSession(ctx, u, in.ID, in.Session)
	case "tune":
		// Admission has already been acknowledged. Waiting for the
		// recorder belongs to startup, outside the private port deadline.
		if in.WaitForInput {
			if err := a.livetv.WaitForRecording(ctx, in.ID); err != nil {
				return nil, err
			}
		}
		in.Caps.DeferLivePlaylist = in.DeferPlaylist
		return h.TuneWithSession(ctx, u, in.ID, in.Caps, in.Session)
	case "tune-preview":
		return a.tuneLibraryLivePreview(ctx, u, in.Direct, in.Caps, in.Session)
	case "tune-direct":
		id, info, err := l.tuneDirectHere(ctx, u, in.Direct, in.Caps, in.Session)
		return frontend.LiveTVSessionInfo{ID: id, MediaInfo: info}, err
	case "release-line":
		return !in.Handover && in.Choices != nil && a.livetv.ReleaseLine(ctx, in.ID, in.Line, u.ID, in.Caps, in.Choices.Pressed), nil
	case "replaced":
		if in.Choices != nil {
			a.livetv.EndPrevious(in.ID, u.ID, in.Caps, in.Choices.Pressed)
		}
		return nil, nil
	case "stop":
		return nil, h.Stop(ctx, in.ID, u)
	case "session":
		if in.Quality != (frontend.LiveTVPlaybackQuality{}) {
			if negotiate, ok := h.(frontend.LiveTVQualityNegotiator); ok {
				return negotiate.SessionWithQuality(ctx, in.ID, u, in.Quality)
			}
		}
		return h.Session(ctx, in.ID, u)
	case "sessions":
		return h.Sessions(ctx, u), nil
	case "catch-up":
		return a.livetv.StartCatchUp(ctx, u, in.CatchUp, in.Caps, in.Session)
	case "seek":
		return a.livetv.SeekCatchUp(ctx, u, in.ID, in.Offset)
	case "touch":
		return nil, l.TouchLiveSession(core.WithLiveAudioShaping(ctx, in.AudioShaping), u, in.ID)
	case "find-catch-up":
		info, ok := h.(frontend.CatchUpSessionFinder).FindCatchUp(ctx, u, in.CatchUp, in.Caps, in.Session)
		if !ok {
			return nil, core.ErrNotFound
		}
		return info, nil
	case "dvr-once":
		job, err := a.livetv.DVRRecordProgramme(ctx, u, in.ID)
		return liveRecording(job), liveRecordError(err)
	case "dvr-series":
		rule, err := a.livetv.DVRRecordSeries(ctx, u, in.ID)
		return liveRecordingRule(rule), liveRecordError(err)
	case "dvr-cancel":
		_, err := a.livetv.DVRCancelJob(ctx, u, in.ID)
		return nil, liveRecordError(err)
	case "dvr-delete":
		return nil, liveRecordError(a.livetv.DVRDeleteRule(ctx, u, in.ID))
	case "dvr-create-rule":
		return a.createLiveRecordingRule(ctx, u, in.ID)
	case "dvr-create":
		if in.Series {
			rule, created, err := a.livetv.DVRCreateSeries(ctx, u, in.ID, in.Recording)
			return liveTVRecordingResult{Rule: liveRecordingRule(rule), Created: created}, liveRecordError(err)
		}
		job, created, err := a.livetv.DVRCreateOnce(ctx, u, in.ID, in.Recording)
		return liveTVRecordingResult{Recording: liveRecording(job), Created: created}, liveRecordError(err)
	case "dvr-update":
		err := a.livetv.DVRUpdateSubscription(ctx, u, in.ID, in.Series, in.Recording)
		if errors.Is(err, dvr.ErrRunning) {
			return nil, frontend.ErrLiveRecordingBusy
		}
		return nil, liveRecordError(err)
	case "dvr-replan":
		return nil, liveRecordError(a.livetv.DVRReplan(ctx, u))
	case "read-catch-up":
		in.Access.Viewer = u
		info, ok := h.(frontend.CatchUpSessionReader).LibraryCatchUpSession(in.Access, in.ID)
		if !ok {
			return nil, core.ErrNotFound
		}
		return info, nil
	default:
		return nil, core.ErrNotFound
	}
}

const liveHolderHeader = "Ether-Live-TV-Holder"

type liveTVMediaRequest struct {
	target         *cluster.Node
	holder         string
	Coordinate     bool
	ViewerID       int64
	Delegated      bool
	Surface        string
	Path, RawPath  string
	AskedFrom      string
	ID, Tail, Base string
	Rep, Number    int
	Init           bool
}

type relayedViewerQuestion struct {
	id        int64
	delegated bool
}

// relayedViewer is liveTVViewer for a piece of a running play.
func (a *App) relayedViewer(ctx context.Context, id int64, delegated bool) (*core.User, error) {
	return mediacheck.Ask(ctx, relayedViewerQuestion{id, delegated}, func(ctx context.Context) (*core.User, error) {
		return a.liveTVViewer(ctx, id, delegated)
	})
}

func (a *App) receiveLiveTVMedia(w http.ResponseWriter, r *http.Request, action string) {
	raw, err := base64.RawURLEncoding.DecodeString(r.Header.Get(liveTVRequestHeader))
	var in liveTVMediaRequest
	if err != nil || len(raw) > 16<<10 || json.Unmarshal(raw, &in) != nil {
		http.Error(w, "Invalid Live TV request", http.StatusBadRequest)
		return
	}
	r = r.WithContext(core.WithLiveApp(core.WithAskedFrom(r.Context(), in.AskedFrom), in.Surface))
	r.URL.Path, r.URL.RawPath = in.Path, in.RawPath
	if in.Coordinate {
		viewer, e := a.relayedViewer(r.Context(), in.ViewerID, in.Delegated)
		if e != nil {
			http.NotFound(w, r)
			return
		}
		if err := a.relayLiveTVMedia(w, r, action, viewer, in); err != nil {
			w.Header().Set(liveTVErrorHeader, base64.RawURLEncoding.EncodeToString([]byte(`{"Code":"unavailable"}`)))
			w.WriteHeader(http.StatusBadGateway)
		}
		return
	}
	if liveIndex(action, in) && a.playStore().Enabled() {
		if holder := a.livetv.ViewerLogin(in.ID); holder != "" {
			w.Header().Set(liveHolderHeader, holder)
		}
	}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { a.serveRelayedLiveTV(w, r, action, in) })
	// The other server vouches for the viewer; this one keeps its own answers.
	play, remote := a.livetv.RelayedPiece(r.URL.Path, in.ID, in.ViewerID, action == "grant")
	if !a.pieceKeeper().Serve(next, w, r, play, fmt.Sprintf("relayed %d %t %s", in.ViewerID, in.Delegated, in.Surface), remote) {
		next.ServeHTTP(w, r)
	}
}

func (a *App) serveRelayedLiveTV(w http.ResponseWriter, r *http.Request, action string, in liveTVMediaRequest) {
	if action == "grant" {
		viewer, ok := a.livetv.AuthenticateMediaGrant(r, func(ctx context.Context, id int64) *core.User {
			u, _ := a.relayedViewer(ctx, id, false)
			return u
		})
		if !ok {
			http.Error(w, "Access denied", http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(viewer.ID)
		return
	}
	u, err := a.relayedViewer(r.Context(), in.ViewerID, in.Delegated)
	if err != nil {
		http.Error(w, "Access denied", http.StatusForbidden)
		return
	}
	switch action {
	case "dash":
		err = a.livetv.ServeDASH(w, r, in.ID, u)
	case "http":
		err = a.livetv.ServeHTTP(w, r, in.ID, u)
	case "dash-part":
		a.livetv.ServeDASHPart(w, r, in.ID, u, in.Rep, in.Number, in.Init)
	case "preview-playlist":
		a.livetv.ServePreviewPlaylist(w, r, in.ID, u)
	case "preview-resource":
		a.livetv.ServePreviewResource(w, r, in.ID, in.Tail, u)
	case "playlist":
		a.livetv.ServePlaylist(w, r, in.ID, u)
	case "segment":
		a.livetv.ServeRelaySegment(w, r, in.ID, in.Number, u)
	case "resource":
		a.livetv.ServeResource(w, r, in.ID, in.Tail, u)
	case "catch-up":
		a.livetv.ServeCatchUpTS(w, r, in.ID, u)
	case "broker":
		(sessionLive{worker: true, app: a, service: a.livetv}).Serve(w, r, u, in.ID, in.Tail, in.Base)
	default:
		http.NotFound(w, r)
	}
	if err != nil {
		failure, _ := json.Marshal(liveTVFailure(err))
		w.Header().Set(liveTVErrorHeader, base64.RawURLEncoding.EncodeToString(failure))
		w.WriteHeader(http.StatusBadGateway)
	}
}

func (a *App) relayLiveTV(w http.ResponseWriter, r *http.Request, path, rawPath string, input *liveTVMediaRequest) error {
	existing := input != nil || (strings.HasPrefix(path, liveTVWorkerPath+"owner/livetv/sessions/") &&
		(r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodDelete))
	var id string
	var target *cluster.Node
	if input != nil {
		target = input.target
		id = input.ID
		input.AskedFrom = core.AskedFrom(r.Context())
	}
	endpoint, tr, err := a.viewerTransport(r.Context(), id, target, existing)
	if err != nil {
		return err
	}
	defer tr.CloseIdleConnections()
	var envelope string
	if input != nil {
		input.Path, input.RawPath = r.URL.Path, r.URL.RawPath
		raw, err := json.Marshal(input)
		if err != nil || len(raw) > 16<<10 {
			return core.ErrNotAvailable
		}
		envelope = base64.RawURLEncoding.EncodeToString(raw)
	}
	proxy := httputil.ReverseProxy{
		Transport: tr,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL.Scheme, p.Out.URL.Host = endpoint.Scheme, endpoint.Host
			p.Out.Host = endpoint.Host
			p.Out.URL.Path, p.Out.URL.RawPath = path, rawPath
			p.Out.URL.RawQuery = p.In.URL.RawQuery
			p.Out.Header.Del(liveTVRequestHeader)
			p.Out.Header.Del(liveTVPublicPathHeader)
			if publicURL, err := url.ParseRequestURI(p.In.RequestURI); err == nil && strings.HasPrefix(publicURL.Path, "/") {
				p.Out.Header.Set(liveTVPublicPathHeader, publicURL.EscapedPath())
			}
			p.Out.Header.Del("Authorization")
			p.Out.Header.Del("Cookie")
			if envelope != "" {
				p.Out.Header.Set(liveTVRequestHeader, envelope)
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			if resp.Header.Get(liveReleasedHeader) != "" {
				return errLiveReleased
			}
			if input != nil {
				input.holder = resp.Header.Get(liveHolderHeader)
				resp.Header.Del(liveHolderHeader)
				if pw, ok := w.(*livePlaylistWriter); ok {
					pw.holder = input.holder
				}
			}
			encoded := resp.Header.Get(liveTVErrorHeader)
			resp.Header.Del(liveTVErrorHeader)
			if encoded != "" {
				raw, _ := base64.RawURLEncoding.DecodeString(encoded)
				var failure liveTVWorkFailure
				if json.Unmarshal(raw, &failure) == nil {
					return failure.err()
				}
				return core.ErrNotAvailable
			}
			return nil
		},
		ErrorHandler: func(_ http.ResponseWriter, _ *http.Request, errIn error) {
			err = errIn
		},
	}
	proxy.ServeHTTP(w, r)
	return err
}

func proxyLiveTVOwner(a *App, section string, local http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.liveTVRemote() {
			ctx, done, err := a.admitLiveTVWork(r.Context())
			if err != nil {
				http.Error(w, "Live TV is unavailable", http.StatusServiceUnavailable)
				return
			}
			defer done()
			local.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		access, ok := admin.RequestAccess(r.Context())
		if !ok || (!access.Owner && !access.Admins) {
			http.Error(w, "Access denied", http.StatusForbidden)
			return
		}
		prefix := liveTVWorkerPath + "owner/" + section
		path, rawPath := r.URL.Path, r.URL.RawPath
		if path == "" {
			path = "/"
		}
		if rawPath != "" {
			rawPath = prefix + rawPath
		}
		if err := a.relayLiveTV(w, r, prefix+path, rawPath, nil); err != nil {
			http.Error(w, "Live TV is unavailable", http.StatusServiceUnavailable)
		}
	})
}

func (a *App) relayLiveTVMedia(w http.ResponseWriter, r *http.Request, action string, viewer *core.User, input liveTVMediaRequest) error {
	if viewer == nil {
		return core.ErrUnauthorized
	}
	input.ViewerID, input.Delegated = viewer.ID, viewer.Delegated
	if p, id, err := a.findLive(r.Context(), input.ID); err != nil {
		if errors.Is(err, core.ErrNotFound) {
			http.NotFound(w, r)
			return nil
		}
		return err
	} else if p != nil {
		return a.serveLiveDoor(w, r, action, input, p, id)
	}
	if !a.liveSessionRemote(input.ID) {
		a.serveRelayedLiveTV(w, r, action, input)
		return nil
	}
	if a.retiringWorker(input.ID) {
		http.NotFound(w, r)
		return nil
	}
	return a.relayLiveTV(w, r, liveTVWorkerPath+"media/"+action, "", &input)
}

func (a *App) authenticateLiveTVWorkerGrant(r *http.Request, active func(context.Context, int64) *core.User) (*core.User, bool) {
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || r.URL.Query().Get(frontend.StreamGrantParam) == "" {
		return nil, false
	}
	session, _ := livetv.MediaCredential(r)
	p, current, lookupErr := a.findLive(r.Context(), session)
	if lookupErr != nil {
		return nil, false
	}
	if p != nil {
		// A piece listed before worker loss still presents the old media
		// capability. Only this session's media paths may use it. The
		// current worker checks access again when serving the piece.
		p.mu.Lock()
		binding := streamgrant.GrantBinding{Token: p.grant, ViewerID: p.tune.ViewerID, Started: !p.stopped}
		p.mu.Unlock()
		if u, ok := streamgrant.AuthenticateGrant(r.Context(), r.Method, r.URL.Query().Get(frontend.StreamGrantParam), binding, active); ok {
			return u, true
		}
	}
	if p != nil && current != session {
		r = r.Clone(r.Context())
		r.URL.Path = strings.Replace(r.URL.Path, "/sessions/"+session+"/", "/sessions/"+current+"/", 1)
		r.URL.RawPath = ""
		if !a.liveSessionRemote(current) {
			return a.livetv.AuthenticateMediaGrant(r, active)
		}
		session = current
	}
	if !a.liveSessionRemote(current) {
		return a.livetv.AuthenticateMediaGrant(r, active)
	}
	endpoint, tr, err := a.viewerTransport(r.Context(), session, nil, true)
	if err != nil {
		return nil, false
	}
	defer tr.CloseIdleConnections()
	raw, err := json.Marshal(liveTVMediaRequest{Path: r.URL.Path, RawPath: r.URL.RawPath})
	if err != nil || len(raw) > 16<<10 {
		return nil, false
	}
	endpoint.Path, endpoint.RawQuery = liveTVWorkerPath+"media/grant", r.URL.RawQuery
	ctx := r.Context()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set(liveTVRequestHeader, base64.RawURLEncoding.EncodeToString(raw))
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	var id int64
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&id) != nil || id <= 0 {
		return nil, false
	}
	viewer := active(ctx, id)
	return viewer, viewer != nil
}

func (a *App) loadPlacedGuide(ctx context.Context, id string) (livetv.PlacedGuideSnapshot, error) {
	if !a.liveTVRemote() {
		return livetv.PlacedGuideSnapshot{}, core.ErrNotAvailable
	}
	return callLiveTVWorker[livetv.PlacedGuideSnapshot](ctx, a, "guide", liveTVWorkRequest{ID: id, Waiting: !livetv.IsBackgroundGuide(ctx)})
}

const liveTVNoticeTopic = "livetv:placement-notice"

type liveTVNotice struct {
	NodeID, Kind, Session string
	ViewerID              int64
}

func (a *App) publishLiveTVNotice(kind, session string) {
	routed := kind == "expired" && a.autoLiveRelay() && livetv.SessionRoute(session) == liveRoute(a.cluster.Self())
	if !a.clustered() || !routed && !a.cfg.Get().Server.NodeRoles.Has(config.RoleLiveTV) {
		return
	}
	node := a.cluster.Self().ID
	if !routed && a.cfg.Get().LiveTV.NodeID != node {
		return
	}
	a.background.Start(func(parent context.Context) {
		a.sendLiveTVNotice(parent, liveTVNotice{NodeID: node, Kind: kind, Session: session})
	})
}

func (a *App) sendLiveTVNotice(parent context.Context, notice liveTVNotice) {
	ctx, cancel := context.WithTimeout(parent, time.Second)
	defer cancel()
	raw, _ := json.Marshal(notice)
	_ = a.cluster.Publish(ctx, liveTVNoticeTopic, raw)
}

// Serving nodes report browse demand without putting a private RPC on the
// guide request path. The worker coalesces notifications across clients.
func (a *App) notePlacedLiveTVActivity() {
	last := a.liveTVActivityAt.Load()
	now := time.Now().UnixMilli()
	if now-last < (15*time.Second).Milliseconds() || !a.liveTVActivityAt.CompareAndSwap(last, now) {
		return
	}
	a.background.Start(func(ctx context.Context) {
		_, _ = callLiveTVWorker[any](ctx, a, "activity", liveTVWorkRequest{})
	})
}

func (a *App) subscribeLiveTVWorker() {
	if !a.clustered() || a.cfg.Get().Server.NodeRoles.Has(config.RoleLiveTV) {
		return
	}
	a.closers = append(a.closers, a.cluster.Subscribe(liveTVNoticeTopic, func(raw []byte) {
		var notice liveTVNotice
		if json.Unmarshal(raw, &notice) != nil {
			return
		}
		if notice.Kind == "record" && a.autoLiveRelay() && notice.NodeID == a.cluster.Self().ID {
			a.livetv.WakeRecorder()
			return
		}
		if notice.Kind == "superseded" && a.autoLiveRelay() && notice.ViewerID > 0 && livetv.SessionRoute(notice.Session) == liveRoute(a.cluster.Self()) {
			a.background.Start(func(ctx context.Context) {
				_ = a.livetv.Stop(ctx, notice.Session, &core.User{ID: notice.ViewerID})
			})
			return
		}
		if a.liveTVRemote() {
			if a.cfg.Get().LiveTV.NodeID != notice.NodeID {
				return
			}
		} else if notice.Kind != "expired" || !a.liveSessionRemote(notice.Session) {
			return
		}
		switch notice.Kind {
		case "lineup":
			a.livetv.InvalidatePlacedGuide()
			a.frontends.notifyLiveLineup(0)
		case "expired":
			a.retiringLive.Delete(notice.Session)
			a.cleanupLiveTVSession(notice.Session)
		}
	}))
}

func (a *App) liveTVSessionExpired(id string) {
	if id == "" || a.nodeDraining() && a.playStore() != nil && livetv.SessionRoute(id) != "" {
		return
	}
	a.publishLiveTVNotice("expired", id)
	a.cleanupLiveTVSession(id)
}

func (a *App) cleanupLiveTVSession(id string) {
	if p, current := a.routedPlay(id); p != nil && current != id {
		return
	}
	if p := a.publicPlay(id); p != nil {
		if rec := p.snapshotRecord(); rec.ID != "" {
			// An expiry belongs to this worker and epoch only. In particular
			// shutdown is no authority to retire a play another server took.
			if a.nodeDraining() {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if !a.playStore().Current(ctx, rec) {
				return
			}
			if over, err := a.playStore().Retire(ctx, rec); err != nil || !over {
				return
			}
		}
		a.forgetTune(p)
		id = p.id
	}
	if a.frontends == nil || a.frontends.broker == nil {
		return
	}
	broker := a.frontends.broker
	a.background.Start(func(parent context.Context) {
		ctx, cancel := context.WithTimeout(parent, 5*time.Second)
		defer cancel()
		broker.CleanupStoppedLive(ctx, id)
	})
}

// awayStreams asks the broker, which is made after Live TV.
type awayStreams struct{ a *App }

func (s awayStreams) broker() *sessions.Broker {
	if s.a.frontends == nil {
		return nil
	}
	return s.a.frontends.broker
}

func (s awayStreams) EndAwayLine(ctx context.Context, viewer int64, caps core.ClientCaps, account string, pressed time.Time) bool {
	return s.a.releaseAwayLine(ctx, viewer, caps, account, pressed)
}

func (s awayStreams) LeftAway(ctx context.Context, viewer int64, caps core.ClientCaps) []core.FilmLeaver {
	if b := s.broker(); b != nil {
		return b.LeftAway(ctx, viewer, caps)
	}
	return nil
}

func (s awayStreams) EndLeftAway(ctx context.Context, viewer int64, caps core.ClientCaps, id string) bool {
	b := s.broker()
	return b != nil && b.EndLeftAway(ctx, viewer, caps, id)
}

func (a *App) placedViewingSessions() []*core.PlaySession {
	if a.livetv == nil {
		return nil
	}
	if !a.liveTVRemote() {
		return a.livetv.DisplayedSessions()
	}
	rows, _ := callLiveTVWorker[[]*core.PlaySession](context.Background(), a, "viewing", liveTVWorkRequest{})
	return rows
}

func (in *liveTVWorkRequest) tuneContext(ctx context.Context) context.Context {
	ctx = core.WithLiveApp(in.restoreTune(ctx), in.Surface)
	if in.AudioShaping != nil {
		ctx = core.WithLiveAudioShaping(ctx, in.AudioShaping)
	}
	if in.VelaPlayback != nil {
		ctx = core.WithVelaLivePlayback(ctx, *in.VelaPlayback)
	}
	in.PIN.Device = in.PINDevice
	ctx = core.WithLivePIN(ctx, in.PIN)
	if in.Handover {
		ctx = core.WithLiveHandover(ctx)
	}
	if in.Moved {
		ctx = core.WithLiveMoved(ctx)
	}
	if in.Local {
		ctx = frontend.WithLocalPlayback(ctx)
	}

	if in.Continue.Next > 0 {
		ctx = livetv.WithContinuation(ctx, in.Continue)
	}
	return ctx
}
