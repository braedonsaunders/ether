package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterplayback/playstate"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/nodewire/outbound"
	"github.com/braedonsaunders/ether/internal/sockerr"
)

// Only the current coordinator can replay a tune. The public
// address remains valid even when the replacement has a different worker ID.
type routedPlay struct {
	tune         liveTVWorkRequest
	id           string
	subscription int64
	format       liveFormat

	mu                   sync.Mutex
	current              string
	started              time.Time
	grant                string // session-scoped media grant on the original playlist
	position             livetv.Continuation
	last                 *livePlaylist
	replayUntil          time.Time
	opening              chan struct{}
	heard                time.Time // when the reading server last answered a request
	cancel               context.CancelFunc
	expire               *time.Timer
	stopped              bool
	record               playstate.PlayRecord
	worker, boot, holder string
	broker               json.RawMessage
	offset, edge         float64
	saved                livetv.Continuation
	savedAt              time.Time
	write                sync.Mutex
	writing, dirty       bool
}

type liveFormat struct {
	container, video, audio string
}

func outputFormat(info *core.MediaInfo) (f liveFormat) {
	// An unprobed HLS passthrough has no codec decision on either end.
	if info == nil {
		return
	}
	f.container = info.Container
	if v := info.Video(); v != nil {
		f.video = v.Codec
	}
	for _, s := range info.Streams {
		if s.Type == "audio" {
			f.audio = s.Codec
			break
		}
	}
	return
}

func (a *App) forgetPrevious(user int64, caps core.ClientCaps, pressed time.Time) {
	a.livePlays.Range(func(_, v any) bool {
		p := v.(*routedPlay)
		if livetv.ReplacesViewer(p.tune.ViewerID, p.tune.Caps, p.tune.Choices.Pressed, user, caps, pressed) {
			a.forgetTune(p)
		}
		return true
	})
}

// Only the entry server knows the player's old address. Other servers
// use the current ID directly, including for Activity and owner Stop.
func (a *App) publicPlay(id string) *routedPlay {
	var match *routedPlay
	a.livePlays.Range(func(_, v any) bool {
		p := v.(*routedPlay)
		p.mu.Lock()
		if p.current == id && !p.stopped {
			match = p
		}
		p.mu.Unlock()
		return match == nil
	})
	return match
}

func (a *App) rememberTune(in liveTVWorkRequest, info frontend.LiveTVSessionInfo) {
	a.keepTune(newRoutedPlay(in, info))
}

func newRoutedPlay(in liveTVWorkRequest, info frontend.LiveTVSessionInfo) *routedPlay {
	in.target, in.viewer = nil, nil
	return &routedPlay{tune: in, id: info.ID, current: info.ID, started: info.StartedAt, subscription: info.SubscriptionID, format: outputFormat(info.MediaInfo)}
}

func (a *App) keepTune(p *routedPlay) {
	p.expire = time.AfterFunc(core.PausedSessionRetention, func() { a.expireTune(p) })
	a.livePlays.Store(p.id, p)
}

// expireTune ends a play that no playlist has come through here for as long as a
// paused one is kept. One its worker still runs goes on: a single long stream
// asks for no playlists. The record is retired with it, as this server would
// otherwise renew it until a restart.
func (a *App) expireTune(p *routedPlay) {
	p.mu.Lock()
	current, rec, stopped := p.current, p.record, p.stopped
	p.mu.Unlock()
	if stopped {
		return
	}
	again := func(after time.Duration) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if !p.stopped {
			p.expire.Reset(after)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var running bool
	if a.liveSessionRemote(current) {
		running, _ = sendLiveTVWorker[bool](ctx, a, "running", liveTVWorkRequest{ID: current})
	} else {
		running = a.livetv.Running(current)
	}
	if running {
		again(core.PausedSessionRetention)
		return
	}
	// Shutdown is no authority to retire a play another server can take.
	if a.playStore().Owns(rec) && !a.nodeDraining() {
		if _, err := a.playStore().Retire(ctx, rec); err != nil {
			again(time.Minute)
			return
		}
	}
	a.forgetTune(p)
	a.cleanupLiveTVSession(p.id)
}

func (a *App) forgetTune(p *routedPlay) {
	a.livePlays.CompareAndDelete(p.id, p)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped = true
	if p.expire != nil {
		p.expire.Stop()
	}
	if p.cancel != nil {
		p.cancel()
	}
}

func (a *App) routedPlay(id string) (*routedPlay, string) {
	if a != nil && livetv.SessionRoute(id) != "" {
		if v, ok := a.livePlays.Load(id); ok {
			p := v.(*routedPlay)
			p.mu.Lock()
			defer p.mu.Unlock()
			return p, p.current
		}
	}
	return nil, id
}

// Keep only the last media list, in the address space of the player. Its
// scoped links must never be replayed on a different surface or grant path.
type livePlaylist struct {
	Action, Surface, Base string
	Body                  string
	Sequence, Start       string
}

func (p *routedPlay) matchesViewer(id int64, delegated bool) bool {
	return p.tune.ViewerID == id && p.tune.Delegated == delegated
}

func liveIndex(action string, in liveTVMediaRequest) bool {
	return action == "playlist" || action == "broker" && in.Tail == "index.m3u8"
}

func (p *routedPlay) playlist(id, action string, in liveTVMediaRequest, pw *livePlaylistWriter) {
	list := strings.ReplaceAll(pw.buf.String(), string(pw.from), string(pw.to))
	count := strings.Count(list, "#EXTINF:")
	if count == 0 {
		return
	}
	number := func(tag string) int64 {
		_, rest, _ := strings.Cut(list, tag)
		n, _, _ := strings.Cut(rest, "\n")
		v, _ := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
		return v
	}
	next := number("#EXT-X-MEDIA-SEQUENCE:") + int64(count)
	disc := number("#EXT-X-DISCONTINUITY-SEQUENCE:") + int64(strings.Count(list, "#EXT-X-DISCONTINUITY\n")) + 1
	p.mu.Lock()
	defer p.mu.Unlock()
	if id == p.current && !p.stopped {
		if p.expire != nil {
			p.expire.Reset(core.PausedSessionRetention)
		}
		if id == p.id && p.grant == "" {
			for _, line := range strings.Split(list, "\n") {
				if strings.HasPrefix(line, "#") || !strings.Contains(line, frontend.StreamGrantParam+"=") {
					continue
				}
				if u, e := url.Parse(line); e == nil {
					p.grant = u.Query().Get(frontend.StreamGrantParam)
				}
				break
			}
		}
		if next >= p.position.Next {
			if liveIndex(action, in) {
				p.replayUntil = time.Time{}
				p.last = &livePlaylist{
					Action: action, Surface: in.Surface, Base: in.Base, Body: list,
					Sequence: pw.Header().Get("X-Ether-Live-Media-Sequence"),
					Start:    pw.Header().Get("X-Ether-Live-Window-Start"),
				}
			}
			p.position = livetv.Continuation{Next: next, Disc: disc}
			if liveIndex(action, in) {
				start, _ := strconv.ParseFloat(p.last.Start, 64)
				if p.offset != 0 && p.last.Start != "" {
					start += p.offset
					p.last.Start = strconv.FormatFloat(start, 'f', 9, 64)
					pw.Header().Set("X-Ether-Live-Window-Start", p.last.Start)
				}
				for _, line := range strings.Split(list, "#EXTINF:")[1:] {
					value, _, _ := strings.Cut(line, ",")
					seconds, _ := strconv.ParseFloat(value, 64)
					start += seconds
				}
				p.edge = max(p.edge, start)
			}
		}
	}
}

// peerConnectLimit is how long another server may take to accept a connection.
const peerConnectLimit = time.Second

// A server that does not answer may still be reading the channel. Its place on
// the provider line is the proof that it has stopped: it closes its connection
// before the place runs out, and nobody can claim the line until then. So it is
// lost when it gives no answer and its place has run out, however it fell silent.
// Never turn a successful "stopped" answer into a new tune.
func (a *App) lostLiveWorker(ctx context.Context, p *routedPlay, id string) bool {
	p.mu.Lock()
	holder := p.holder
	p.mu.Unlock()
	if holder == "" {
		return a.lostLinelessWorker(ctx, p, id)
	}
	ctx, done := context.WithCancel(ctx)
	defer done()
	// The place is looked up beside the question: a database that says nothing
	// must not keep a server that answers from being asked.
	ran := a.placeRunsOut(ctx, holder)
	for silent := false; ctx.Err() == nil; silent = true {
		reply := make(chan [2]bool, 1)
		go func() {
			answered, lost := a.askLiveWorker(ctx, id)
			reply <- [2]bool{answered, lost}
		}()
		var got [2]bool
		select {
		case got = <-reply:
		case <-ran:
			// It has been asked once before, and said nothing.
			if silent {
				return true
			}
			got = <-reply
		}
		if answered, lost := got[0], got[1]; answered {
			return lost
		}
		select {
		case <-ran:
			return true
		case <-ctx.Done():
		case <-time.After(200 * time.Millisecond):
		}
	}
	return false
}

// placeRunsOut is closed once holder's place on the provider line has run out. A
// lookup without an answer says nothing, and is made again.
func (a *App) placeRunsOut(ctx context.Context, holder string) <-chan struct{} {
	ran := make(chan struct{})
	go func() {
		for ctx.Err() == nil {
			look, done := context.WithTimeout(ctx, peerConnectLimit)
			left, err := a.livetv.PlaceLeft(look, holder)
			done()
			wait := 200 * time.Millisecond
			if err == nil {
				if left <= 0 {
					close(ran)
					return
				}
				wait = min(left, wait)
			}
			select {
			case <-ctx.Done():
			case <-time.After(wait):
			}
		}
	}()
	return ran
}

// askLiveWorker asks about this exact session on a fresh connection, of a server
// known from before: it is about a running channel. A server that gave Live TV
// up has ended everything it read.
func (a *App) askLiveWorker(ctx context.Context, id string) (answered, lost bool) {
	check, cancel := context.WithTimeout(forRunningLiveTV(ctx), peerConnectLimit)
	defer cancel()
	running, err := sendLiveTVWorker[bool](check, a, "running", liveTVWorkRequest{ID: id})
	if errors.Is(err, errLiveReleased) {
		return true, true
	}
	if err != nil {
		return false, false
	}
	if !running {
		a.cleanupLiveTVSession(id)
	}
	return true, false
}

// lostLinelessWorker judges a server whose play holds no counted provider line,
// so that no place can prove anything: by two refusals, its membership, or three
// seconds without an answer. Opening the channel elsewhere takes the database, and
// one that says nothing says nothing about that server: silence counts only where
// the members could be read.
func (a *App) lostLinelessWorker(ctx context.Context, p *routedPlay, id string) bool {
	ctx, done := context.WithTimeout(ctx, 3*time.Second)
	defer done()
	p.mu.Lock()
	worker, boot := p.worker, p.boot
	p.mu.Unlock()
	var previousRefusal, known bool
	for ctx.Err() == nil {
		// Asking about a running channel takes no database.
		check, cancel := context.WithTimeout(forRunningLiveTV(ctx), time.Second)
		running, err := sendLiveTVWorker[bool](check, a, "running", liveTVWorkRequest{ID: id})
		cancel()
		if errors.Is(err, errLiveReleased) {
			return true
		}
		if err == nil {
			if !running {
				a.cleanupLiveTVSession(id)
			}
			return false
		}
		refused := errors.Is(err, outbound.ErrEndpointUnavailable) || sockerr.IsConnReset(err)
		if refused && previousRefusal {
			return true
		}
		previousRefusal = refused
		if nodes, e := a.cluster.Nodes(ctx); e == nil {
			known = true
			found := false
			for _, n := range nodes {
				if n.Live && worker != "" && n.ID == worker && n.Incarnation != "" && n.Incarnation != boot {
					// Membership changes where we can tune. It says
					// nothing about who still reads a provider line.
					return true
				}
				if n.Live && liveRoute(n) == livetv.SessionRoute(id) {
					found = true
					break
				}
			}
			if !found {
				return true
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(250 * time.Millisecond):
		}
	}
	return known && errors.Is(ctx.Err(), context.DeadlineExceeded)
}

const liveRecoveryBudget = livetv.LoginPlaceFor + 15*time.Second

// A failed reopening can be retried, but only a fresh worker list
// resets the deadline for replaying old addresses.
func (p *routedPlay) workerLost(now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.replayUntil.IsZero() {
		p.replayUntil = now.Add(liveRecoveryBudget)
	}
}

// One attempt per play, shared by overlapping media and access requests.
// A busy line can outlive the HTTP request. Its normal claim still applies.
func (a *App) recoverLive(ctx context.Context, p *routedPlay, id string, deadline time.Time) bool {
	if ctx.Err() != nil || !a.liveSessionRemote(id) {
		return false
	}
	p.mu.Lock()
	if p.stopped || p.current != id {
		changed := !p.stopped
		p.mu.Unlock()
		return changed
	}
	if p.opening == nil {
		job, done, ok := a.background.Enter(context.Background())
		if !ok {
			p.mu.Unlock()
			return false
		}
		job, cancel := context.WithTimeout(job, liveRecoveryBudget)
		p.opening, p.cancel = make(chan struct{}), cancel
		go func() {
			defer done()
			defer cancel()
			defer func() {
				p.mu.Lock()
				close(p.opening)
				p.opening, p.cancel = nil, nil
				p.mu.Unlock()
			}()
			if !a.lostLiveWorker(job, p, id) {
				return
			}
			if rec := p.snapshotRecord(); rec.ID != "" && !a.playStore().Current(job, rec) {
				return
			}
			p.workerLost(time.Now())
			a.reopenLive(job, p, id)
		}()
	}
	wait := p.opening
	p.mu.Unlock()
	select {
	case <-ctx.Done():
		return false
	case <-time.After(time.Until(deadline)):
		return false
	case <-wait:
		p.mu.Lock()
		defer p.mu.Unlock()
		return !p.stopped && p.current != id
	}
}

type liveRetry struct {
	skip     string
	position livetv.Continuation
}
type liveRetryKey struct{}

func (a *App) reopenLive(ctx context.Context, p *routedPlay, id string) {
	in := p.tune
	ctx = in.tuneContext(ctx)
	if p.snapshotRecord().ID != "" {
		in.Caps.LiveAdmissionID = p.id
	}
	p.mu.Lock()
	retry := liveRetry{livetv.SessionRoute(id), p.position}
	started := p.started
	p.mu.Unlock()
	if started.IsZero() {
		started = in.Choices.Pressed
	}
	ctx = context.WithValue(ctx, liveRetryKey{}, retry)
	ctx = livetv.WithContinuation(ctx, retry.position)
	for ctx.Err() == nil {
		if rec := p.snapshotRecord(); rec.ID != "" {
			if !a.playStore().Current(ctx, rec) || a.liveOrder(ctx, p, false) != nil {
				return
			}
		}
		// A switch through another entry may have outlived the worker
		// and its expiry notice. Only a newer tune can displace this one.
		if a.playback != nil && in.Caps.ClientID != "" {
			for _, next := range a.playback.NewerChannels(ctx, in.ViewerID, in.Caps.ClientID, started) {
				if next.ID != id && next.ID != p.id && livetv.ReplacesViewer(in.ViewerID, in.Caps, started, next.UserID, next.Client, next.StartedAt) {
					a.cleanupLiveTVSession(id)
					return
				}
			}
		}
		u, err := a.liveTVViewer(ctx, in.ViewerID, in.Delegated)
		if err != nil || !a.cfg.Get().LiveTV.AppsOffered() {
			return
		}
		local, info, err, handled := a.routeLiveTune(ctx, u, in.ID, in.Direct, in.Caps, in.Session)
		if !handled {
			local = livetv.WithViewerRoute(local, liveRoute(a.cluster.Self()), true, a.endPreviousLive)
			if in.Direct != nil {
				info.ID, info.MediaInfo, err = (sessionLive{app: a, service: a.livetv}).tuneDirectHere(local, u, in.Direct, in.Caps, in.Session)
			} else {
				info, err = a.livetv.Frontend().TuneWithSession(local, u, in.ID, in.Caps, in.Session)
			}
		}
		if err == nil {
			p.mu.Lock()
			stopped := p.stopped || outputFormat(info.MediaInfo) != p.format
			if !stopped {
				p.current, p.started = info.ID, info.StartedAt
				if p.record.ID != "" {
					p.workerNode(a)
					p.offset = p.edge
				}
			}
			a.retireLiveWorker(id, in.ViewerID)
			p.mu.Unlock()
			if !stopped {
				a.checkpointPlaylist(p, info.ID, "", true)
			}
			if stopped {
				a.forgetTune(p)
				a.cleanupLiveTVSession(p.id)
				c, done := context.WithTimeout(context.Background(), 2*time.Second)
				defer done()
				_ = (sessionLive{app: a, service: a.livetv}).Stop(c, u, info.ID)
			}
			return
		}
		if !errors.Is(err, livetv.ErrProviderBusy) && !errors.Is(err, core.ErrStreamLimit) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// A private network failure can leave the old worker serving this viewer.
// The cluster notice can still reach it. Retry the exact ID independently
// of the player and its public mapping until this boot confirms the stop.
func (a *App) retireLiveWorker(id string, viewer int64) {
	a.retiringLive.Store(id, struct{}{})
	if !a.background.Start(func(ctx context.Context) {
		defer a.retiringLive.Delete(id)
		ctx, cancel := context.WithTimeout(ctx, core.PausedSessionRetention)
		defer cancel()
		a.sendLiveTVNotice(ctx, liveTVNotice{Kind: "superseded", Session: id, ViewerID: viewer})
		for delay := time.Second; a.retiringWorker(id) && !a.stopOldWorker(ctx, id); delay = min(delay*2, 5*time.Second) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
		}
	}) {
		a.retiringLive.Delete(id)
	}
}

func (a *App) retiringWorker(id string) bool {
	_, ok := a.retiringLive.Load(id)
	return ok
}

func (a *App) stopOldWorker(ctx context.Context, id string) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	nodes, err := a.cluster.Nodes(ctx)
	if err != nil {
		return false
	}
	for _, n := range nodes {
		if n.Live && liveRoute(n) == livetv.SessionRoute(id) {
			// Bypass the public mapping, which now addresses the replacement.
			_, err = sendLiveTVWorker[any](ctx, a, "owner-stop", liveTVWorkRequest{ID: id, target: &n})
			return err == nil || errors.Is(err, core.ErrNotFound)
		}
	}
	return true // The original boot has left membership.
}

// A connected socket can go silent. Check the worker separately while
// waiting for headers. Slow media from a responsive worker keeps its normal
// deadlines. Once bytes arrive we cannot replay this response.
func (a *App) watchLiveReply(ctx context.Context, p *routedPlay, id string, deadline time.Time) (context.Context, func()) {
	call, cancel := context.WithCancel(ctx)
	take := func() {
		if a.recoverLive(call, p, id, deadline) {
			cancel()
			return
		}
		p.mu.Lock()
		pending := p.opening != nil || p.stopped || p.current != id
		p.mu.Unlock()
		if pending {
			cancel()
		}
	}
	check := time.AfterFunc(500*time.Millisecond, take)
	// After a silence the reader's place is looked up beside the request, which
	// waits for nothing: one whose place ran out is taken over at once.
	if holder := p.quietPlace(); holder != "" {
		go func() {
			if left, err := a.livetv.PlaceLeft(call, holder); err == nil && left <= 0 {
				check.Stop()
				take()
			}
		}()
	}
	traced := httptrace.WithClientTrace(call, &httptrace.ClientTrace{GotFirstResponseByte: func() { check.Stop() }})
	return traced, func() { check.Stop(); cancel() }
}

func callLiveTVWorker[T any](ctx context.Context, a *App, method string, in liveTVWorkRequest) (out T, err error) {
	id := in.ID
	if method == "allowed-session" {
		id = in.Session
	}
	if in.target != nil {
		return sendLiveTVWorker[T](ctx, a, method, in)
	}
	// Decided before the play is looked for, which can take it over.
	if method == "stop" && !frontend.IsByViewer(ctx) && a.playStore() != nil && livetv.SessionRoute(id) != "" {
		if local, _ := a.routedPlay(id); local == nil || in.ViewerID == local.tune.ViewerID {
			return out, a.dropLive(ctx, id, in)
		}
	}
	local, localCurrent := a.routedPlay(id)
	p, current, err := a.findLive(ctx, id)
	if err != nil {
		return out, err
	}
	if p == nil {
		if livetv.SessionRoute(id) != "" && !a.liveSessionRemote(id) {
			v, e := a.liveTVControl(ctx, method, in)
			out, _ = v.(T)
			return out, e
		}
		return sendLiveTVWorker[T](ctx, a, method, in)
	}
	stop := method == "owner-stop" || method == "stop" && in.ViewerID == p.tune.ViewerID
	if stop {
		// Another server may have the channel by now, or this one's idea of it
		// may be old. The viewer's Stop ends every input that reads it.
		var others []string
		if a.playStore() != nil {
			if rec, e := a.playStore().Lookup(ctx, "live", p.id); e == nil {
				if latest, e := decodeLive(rec); e == nil {
					others = append(others, latest.current)
				}
			}
		}
		if err := a.stopLiveRecord(ctx, p.snapshotRecord()); err != nil {
			return out, err
		}
		if local != nil && local != p {
			a.forgetTune(local)
			others = append(others, localCurrent)
		}
		for _, other := range others {
			if other != current {
				a.retireLiveWorker(other, p.tune.ViewerID)
			}
		}
		p.mu.Lock()
		opening := p.opening != nil && p.current == current
		if opening {
			p.stopped = true
			p.cancel()
		}
		current = p.current
		p.mu.Unlock()
		if opening {
			a.forgetTune(p)
		}
	}
	if method == "allowed-session" {
		in.Session = current
	} else {
		in.ID = current
	}
	if !a.liveSessionRemote(current) {
		v, e := a.liveTVControl(ctx, method, in)
		out, _ = v.(T)
		err = e
	} else {
		call := ctx
		if method == "running" {
			// A lazy open asks this before serving the playlist. Uncertain
			// means still running. The media request drives recovery.
			var cancel context.CancelFunc
			call, cancel = context.WithTimeout(ctx, time.Second)
			defer cancel()
		}
		if method == "allowed-session" && in.ViewerID == p.tune.ViewerID {
			var cancel func()
			call, cancel = a.watchLiveReply(ctx, p, current, time.Now().Add(6*time.Second))
			defer cancel()
		}
		out, err = sendLiveTVWorker[T](call, a, method, in)
		if method == "allowed-session" && call.Err() != nil && ctx.Err() == nil {
			if _, next := a.routedPlay(id); next != current {
				in.Session = id
				return callLiveTVWorker[T](ctx, a, method, in)
			}
			return out, core.ErrNotAvailable
		}
	}
	if stop && (err == nil || errors.Is(err, core.ErrNotFound)) {
		a.forgetTune(p)
		if a.retiringWorker(id) && a.stopOldWorker(ctx, id) {
			a.retiringLive.Delete(id)
		}
	}
	if method == "allowed-session" && in.ViewerID == p.tune.ViewerID && (errors.Is(err, core.ErrNotAvailable) || errors.Is(err, context.DeadlineExceeded)) {
		if a.recoverLive(ctx, p, current, time.Now().Add(5*time.Second)) {
			in.Session = id
			return callLiveTVWorker[T](ctx, a, method, in)
		}
		if found, _ := a.routedPlay(id); found == nil {
			return out, core.ErrNotFound
		}
	}
	if w, ok := any(&out).(*frontend.LiveWindow); ok && err == nil {
		p.mu.Lock()
		w.Anchor.WindowStartSeconds += p.offset
		w.LiveEdgeSeconds += p.offset
		p.mu.Unlock()
	}
	if info, ok := any(&out).(*frontend.LiveTVSessionInfo); ok && err == nil {
		info.ID, info.SubscriptionID = p.id, p.subscription
	}
	return out, err
}

// A playlist error ends playback in some players even with Retry-After.
// Leave the list unchanged until the first discontinuity on the new worker.
// Pieces have no cached bytes and use the player's fragment retry budget.
func (p *routedPlay) pendingReply(w http.ResponseWriter, r *http.Request, action string, in liveTVMediaRequest, allowed func() error) bool {
	p.mu.Lock()
	pending, last := (p.opening != nil || !p.replayUntil.IsZero()) && !p.stopped && p.current == in.ID, p.last
	if !p.replayUntil.IsZero() && !time.Now().Before(p.replayUntil) {
		last = nil
	}
	p.mu.Unlock()
	if !pending || r.Context().Err() != nil || !p.matchesViewer(in.ViewerID, in.Delegated) {
		return false
	}
	h := w.Header()
	if liveIndex(action, in) {
		if last == nil || last.Action != action || last.Surface != in.Surface || last.Base != in.Base {
			return false
		}
		if err := allowed(); err != nil {
			if temporaryIdentityStoreFailure(err) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
				errors.Is(err, core.ErrNotAvailable) || errors.Is(err, core.PlaybackPolicyUnavailable) {
				// Nobody could say, which is no refusal: the app asks again.
				return false
			}
			http.NotFound(w, r)
			return true
		}
		h.Set("Content-Type", "application/vnd.apple.mpegurl")
		h.Set("Cache-Control", "no-store")
		if last.Sequence != "" {
			h.Set("X-Ether-Live-Media-Sequence", last.Sequence)
			h.Set("X-Ether-Live-Window-Start", last.Start)
			h.Add("Access-Control-Expose-Headers", "X-Ether-Live-Media-Sequence, X-Ether-Live-Window-Start")
		}
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = io.WriteString(w, last.Body)
		}
		return true
	}
	h.Set("Retry-After", "1")
	w.WriteHeader(http.StatusServiceUnavailable)
	return true
}

func (p *routedPlay) hasList() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.last != nil
}

// liveReplyBudget is how long a media request may take to be answered. A player
// that has a list to go on with is given up on sooner.
func liveReplyBudget(index, haveList bool) time.Duration {
	switch {
	case !haveList:
		return 6 * time.Second
	case index:
		return 2 * time.Second
	}
	// Leave room for fragment retries through a busy provider claim.
	return 3 * time.Second
}

// untilReply ends a request to another server that has not begun its reply
// within budget: a connected one that says nothing is waited for without end.
func untilReply(ctx context.Context, budget time.Duration) (context.Context, func()) {
	call, cancel := context.WithCancel(ctx)
	silent := time.AfterFunc(budget, cancel)
	traced := httptrace.WithClientTrace(call, &httptrace.ClientTrace{GotFirstResponseByte: func() { silent.Stop() }})
	return traced, func() { silent.Stop(); cancel() }
}

// Count the initial wait for headers against the same deadline as recovery.
// Joining an opening avoids another request to the unresponsive worker.
func (a *App) relayRoutedMedia(w http.ResponseWriter, r *http.Request, action string, in liveTVMediaRequest, p *routedPlay) error {
	path := liveTVWorkerPath + "media/" + action
	if !p.matchesViewer(in.ViewerID, in.Delegated) {
		return a.relayLiveTV(w, r, path, "", &in)
	}
	budget := liveReplyBudget(liveIndex(action, in), p.hasList())
	deadline := time.Now().Add(budget)
	p.mu.Lock()
	opening := p.opening
	p.mu.Unlock()
	if opening != nil {
		select {
		case <-r.Context().Done():
			return r.Context().Err()
		case <-time.After(budget):
			return core.ErrNotAvailable
		case <-opening:
			// If only the health check ran, continue with the original worker.
			if found, next := a.routedPlay(p.id); found != p || next != in.ID {
				return core.ErrNotAvailable
			}
		}
	}
	call, done := a.watchLiveReply(r.Context(), p, in.ID, deadline)
	defer done()
	err := a.relayLiveTV(w, r.WithContext(call), path, "", &in)
	if err == nil {
		p.mu.Lock()
		p.heard = time.Now()
		p.mu.Unlock()
	} else if call.Err() == nil {
		a.recoverLive(call, p, in.ID, deadline)
	}
	return err
}

// quietPlace is the reader's place when it has not answered for a while: a place
// renewed just before an answer still stands.
func (p *routedPlay) quietPlace() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if time.Since(p.heard) <= 3*time.Second {
		return ""
	}
	return p.holder
}

func (a *App) serveRoutedPlay(w http.ResponseWriter, r *http.Request, action string, in liveTVMediaRequest, p *routedPlay, id string) error {
	in.ID = id
	pw := &livePlaylistWriter{ResponseWriter: w, from: []byte("/livetv/sessions/" + id + "/"), to: []byte("/livetv/sessions/" + p.id + "/")}
	if !a.liveSessionRemote(id) {
		a.serveRelayedLiveTV(pw, r, action, in)
		if liveIndex(action, in) && p.snapshotRecord().ID != "" {
			pw.holder = a.livetv.ViewerLogin(id)
		}
	} else if err := a.relayRoutedMedia(pw, r, action, in, p); err != nil {
		if p.pendingReply(w, r, action, in, func() error {
			ctx, done := context.WithTimeout(core.WithLiveApp(r.Context(), in.Surface), liveReplyBudget(true, true))
			defer done()
			viewer, err := a.liveTVViewer(ctx, in.ViewerID, in.Delegated)
			if err != nil {
				return err
			}
			l := sessionLive{app: a, service: a.livetv, cached: a.catalog.CachedGet}
			if p.tune.Direct != nil {
				return l.DirectAllowed(ctx, viewer, p.tune.Direct)
			}
			return l.Allowed(ctx, viewer, p.tune.ID)
		}) {
			return nil
		}
		found, next := a.routedPlay(p.id)
		if found == nil {
			if p.snapshotRecord().ID == "" {
				http.Error(w, "Live session ended", http.StatusGone)
				return nil
			}
			http.NotFound(w, r)
			return nil
		}
		if p.matchesViewer(in.ViewerID, in.Delegated) && next != id {
			return a.serveRoutedPlay(w, r, action, in, p, next)
		}
		return err
	}
	if pw.playlist && (pw.status == 0 || pw.status == http.StatusOK) && p.matchesViewer(in.ViewerID, in.Delegated) {
		p.playlist(id, action, in, pw)
		if liveIndex(action, in) {
			a.checkpointPlaylist(p, id, pw.holder, false)
		}
	}
	pw.finish()
	return nil
}
