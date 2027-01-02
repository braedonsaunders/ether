package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterplayback/playstate"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/livetv"
)

// The play store seals this record, including the scoped grants. No media,
// login PIN, in-process handles or worker selection hints are needed to resume.
type liveBinding struct {
	Tune                           liveTVWorkRequest
	Current, Worker, Boot, Holder  string
	Subscription                   int64
	Started                        time.Time
	Container, Video, Audio, Grant string
	Position                       livetv.Continuation
	Last                           *livePlaylist
	ReplayUntil                    time.Time
	Offset, Edge                   float64
	Broker                         json.RawMessage
}

func (a *App) livePublic(id string) bool {
	return a.liveSessionRemote(id) || a != nil && a.playStore() != nil && livetv.SessionRoute(id) != ""
}

func (p *routedPlay) workerNode(a *App) {
	p.worker, p.boot, p.holder = "", "", ""
	tag := livetv.SessionRoute(p.current)
	self := a.cluster.Self()
	if liveRoute(self) == tag {
		p.worker, p.boot = self.ID, self.Incarnation
		return
	}
	if kept := a.members.Load(); kept != nil {
		for _, n := range kept.nodes {
			if liveRoute(n) == tag {
				p.worker, p.boot = n.ID, n.Incarnation
				return
			}
		}
	}
}

// Serialize writers separately. A slow store must not block a worker read,
// playlist update, or the in-memory access check.
func (p *routedPlay) save(ctx context.Context, store *playstate.PlayStore) error {
	p.write.Lock()
	defer p.write.Unlock()
	p.mu.Lock()
	if p.record.ID == "" || p.stopped {
		p.mu.Unlock()
		return core.ErrNotFound
	}
	in := p.tune
	in.PIN = core.LivePIN{}
	in.ShareOnly, in.RecordingOnly, in.WaitForInput = false, false, false
	in.Continue = livetv.Continuation{}
	snapshot := liveBinding{
		Tune: in, Current: p.current, Worker: p.worker, Boot: p.boot, Holder: p.holder,
		Subscription: p.subscription, Started: p.started, Container: p.format.container, Video: p.format.video, Audio: p.format.audio,
		Grant: p.grant, Position: p.position, Last: p.last, ReplayUntil: p.replayUntil, Offset: p.offset, Edge: p.edge, Broker: p.broker,
	}
	rec := p.record
	p.mu.Unlock()
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	rec.Payload = raw
	rec, err = store.Save(ctx, rec)
	if err == nil {
		p.mu.Lock()
		rec.Payload = nil
		rec.Alias = p.record.Alias
		p.record = rec
		p.saved = snapshot.Position
		p.savedAt = time.Now()
		p.mu.Unlock()
	}
	return err
}

func (l sessionLive) BindLive(ctx context.Context, id, alias string, binding json.RawMessage) error {
	if l.app == nil || l.app.playStore() == nil {
		return nil
	}
	p, _ := l.app.routedPlay(id)
	if p == nil {
		return nil
	}
	p.mu.Lock()
	if p.record.ID == "" {
		p.mu.Unlock()
		return nil
	}
	p.record.Alias, p.broker = alias, binding
	p.mu.Unlock()
	return p.save(ctx, l.app.playStore())
}

func decodeLive(rec playstate.PlayRecord) (*routedPlay, error) {
	var b liveBinding
	if json.Unmarshal(rec.Payload, &b) != nil || rec.Viewer != b.Tune.ViewerID || b.Tune.Choices == nil || livetv.SessionRoute(b.Current) == "" {
		return nil, core.ErrNotFound
	}
	rec.Payload = nil
	b.Tune.restoreTune(context.Background())
	return &routedPlay{tune: b.Tune, id: rec.ID, current: b.Current, started: b.Started, subscription: b.Subscription,
		format: liveFormat{b.Container, b.Video, b.Audio}, record: rec, worker: b.Worker, boot: b.Boot, holder: b.Holder,
		grant: b.Grant, position: b.Position, last: b.Last, replayUntil: b.ReplayUntil, offset: b.Offset, edge: b.Edge, broker: b.Broker, saved: b.Position}, nil
}

// Only the coordinator caches a play. Other doors use this read to locate
// the current worker, even when the original public ID points at a dead boot.
func (a *App) findLive(ctx context.Context, id string) (*routedPlay, string, error) {
	p, current := a.routedPlay(id)
	if a == nil || a.playStore() == nil || livetv.SessionRoute(id) == "" {
		return p, current, nil
	}
	ask, answered := context.WithCancel(ctx)
	defer answered()
	var kept playstate.PlayRecord
	if p != nil {
		p.mu.Lock()
		kept = p.record
		p.mu.Unlock()
		if kept.ID == "" || a.playStore().Readable(ctx, kept) {
			return p, current, nil
		}
		// A request can ask before this server knows that no server reaches the
		// database. It must not go on waiting once it does.
		if a.playStore().Owns(kept) {
			go func() {
				for !a.databaseAwayForAll() {
					select {
					case <-ask.Done():
						return
					case <-time.After(250 * time.Millisecond):
					}
				}
				answered()
			}()
		}
	}
	rec, err := a.playStore().Lookup(ask, "live", id)
	if err != nil && ctx.Err() == nil && ask.Err() != nil && a.playStore().Readable(ctx, kept) {
		return p, current, nil
	}
	if p == nil && errors.Is(err, core.ErrNotFound) {
		known, e := a.playStore().Known(ctx, "live", id)
		if e != nil {
			return nil, id, e
		}
		if !known {
			return nil, id, nil
		}
	}
	if err != nil {
		return nil, id, err
	}
	if !rec.Pending {
		rec, err = a.playStore().Claim(ctx, rec)
		if err != nil {
			if !errors.Is(err, playstate.ErrPending) && !errors.Is(err, playstate.ErrDenied) {
				return nil, id, err
			}
			rec, err = a.playStore().Lookup(ctx, "live", id)
			if err != nil {
				return nil, id, err
			}
		}
	}
	return a.installLive(rec)
}

func (a *App) installLive(rec playstate.PlayRecord) (*routedPlay, string, error) {
	p, err := decodeLive(rec)
	if err != nil {
		return nil, rec.ID, err
	}
	if !a.playStore().Owns(rec) {
		return p, p.current, nil
	}
	for {
		p.mu.Lock()
		p.expire = time.AfterFunc(core.PausedSessionRetention, func() { a.expireTune(p) })
		installed := p.current
		prev, loaded := a.livePlays.LoadOrStore(p.id, p)
		p.mu.Unlock()
		if !loaded {
			return p, installed, nil
		}
		p.expire.Stop()
		old := prev.(*routedPlay)
		old.mu.Lock()
		valid := old.record.Epoch >= rec.Epoch && !old.stopped
		current := old.current
		old.mu.Unlock()
		if valid {
			return old, current, nil
		}
		a.forgetTune(old)
	}
}

// A newer press wins even when the worker died before sending its expiry
// notification. A retune uses the original press, never the recovery time.
func (a *App) liveOrder(ctx context.Context, p *routedPlay, replace bool) error {
	in := p.tune
	if in.Caps.ClientID == "" || in.Handover {
		return nil
	}
	store := a.playStore()
	records, err := store.List(ctx, "live", in.ViewerID, in.Caps.ClientID)
	if err != nil {
		return err
	}
	for _, rec := range records {
		if rec.ID == p.id {
			continue
		}
		other, err := decodeLive(rec)
		if err != nil {
			return err
		}
		next := other.tune
		if livetv.ReplacesViewer(in.ViewerID, in.Caps, in.Choices.Pressed, next.ViewerID, next.Caps, next.Choices.Pressed) {
			return core.ErrNotFound
		}
		if replace && livetv.ReplacesViewer(next.ViewerID, next.Caps, next.Choices.Pressed, in.ViewerID, in.Caps, in.Choices.Pressed) {
			if err := a.stopLiveRecord(ctx, rec); err != nil {
				return err
			}
		}
	}
	return nil
}

// stopLiveRecord is the viewer's Stop of a channel, or the owner's.
func (a *App) stopLiveRecord(ctx context.Context, rec playstate.PlayRecord) error {
	if rec.ID == "" {
		return nil
	}
	store := a.playStore()
	for {
		err := store.Stop(ctx, rec)
		if !errors.Is(err, playstate.ErrDenied) {
			return err
		}
		rec, err = store.Lookup(ctx, "live", rec.ID)
		if errors.Is(err, core.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (a *App) routeLiveTune(ctx context.Context, viewer *core.User, id string, direct *frontend.DirectLiveTarget, caps core.ClientCaps, session string) (context.Context, frontend.LiveTVSessionInfo, error, bool) {
	_, retry := ctx.Value(liveRetryKey{}).(liveRetry)
	if a == nil || !a.playStore().Enabled() || retry || viewer == nil || !a.liveTVWorkAllowed() {
		return a.selectLiveTune(ctx, viewer, id, direct, caps, session)
	}
	in := liveTVWorkFor(ctx, viewer)
	in.ID, in.Direct, in.Caps, in.Session = id, direct, liveTVClientCaps(caps), session
	in.DeferPlaylist = caps.DeferLivePlaylist
	in.prepareTune(ctx, a)
	ctx = core.WithPressed(ctx, in.Choices.Pressed)
	local, info, err, handled := a.selectLiveTune(ctx, viewer, id, direct, caps, session)
	if !handled {
		local = livetv.WithViewerRoute(local, liveRoute(a.cluster.Self()), false, a.endPreviousLive)
		if direct != nil {
			info.ID, info.MediaInfo, err = (sessionLive{app: a, service: a.livetv}).tuneDirectHere(local, viewer, direct, caps, session)
		} else {
			info, err = a.livetv.Frontend().TuneWithSession(local, viewer, id, in.Caps, session)
		}
	}
	if err != nil {
		return ctx, info, err, true
	}
	p := newRoutedPlay(in, info)
	p.record = playstate.PlayRecord{ID: info.ID, Kind: "live", Viewer: in.ViewerID, Device: in.Caps.ClientID}
	p.workerNode(a)
	if err = p.save(ctx, a.playStore()); err == nil {
		err = a.liveOrder(ctx, p, true)
	}
	if err != nil {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		if p.record.Epoch > 0 {
			_, _ = a.playStore().Retire(c, p.record)
		}
		if a.liveSessionRemote(info.ID) {
			_, _ = sendLiveTVWorker[any](c, a, "stop", liveTVWorkRequest{ID: info.ID, ViewerID: in.ViewerID})
		} else {
			_ = a.livetv.Stop(c, info.ID, viewer)
		}
		return ctx, frontend.LiveTVSessionInfo{}, err, true
	}
	a.keepTune(p)
	return ctx, info, nil, true
}

func (p *routedPlay) snapshotRecord() playstate.PlayRecord {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.record
}

// Deliver through the coordinator while it is up. A failure before headers
// leaves the response untouched so the same request can wait for the epoch.
func (a *App) serveLiveDoor(w http.ResponseWriter, r *http.Request, action string, in liveTVMediaRequest, p *routedPlay, current string) error {
	rec := p.snapshotRecord()
	if !p.matchesViewer(in.ViewerID, in.Delegated) {
		http.NotFound(w, r)
		return nil
	}
	if rec.Pending && liveIndex(action, in) {
		if in.Coordinate {
			return core.ErrNotAvailable
		}
		ctx := r.Context()
		if peer, endpoint, ok := a.fullServerPeer(ctx, rec.Node); ok && peer.Boot == rec.Boot {
			call := in
			call.Coordinate = true
			call.target = &cluster.Node{ID: rec.Node, Incarnation: rec.Boot, InternalAddress: endpoint}
			// A coordinator that says nothing is left to its lease. It can spend
			// its own wait for the worker before it answers.
			asked, done := untilReply(ctx, liveReplyBudget(true, p.hasList())+time.Second)
			err := a.relayLiveTV(w, r.WithContext(asked), liveTVWorkerPath+"media/"+action, "", &call)
			done()
			if err == nil {
				return nil
			}
		}
		store := a.playStore()
		for ctx.Err() == nil {
			next, err := store.Wait(ctx, rec)
			if err == nil && !next.Pending {
				next, err = store.Claim(ctx, next)
				if err == nil {
					p, current, err = a.installLive(next)
					if err != nil {
						return err
					}
					break
				}
			}
			rec, err = store.Lookup(ctx, "live", rec.ID)
			if err != nil {
				if errors.Is(err, core.ErrNotFound) {
					http.NotFound(w, r)
					return nil
				}
				return err
			}
			if rec.Pending {
				// The live owner renewed, or another door won the claim.
				// Serve the running worker without opening another input.
				p, current, err = a.installLive(rec)
				if err != nil {
					return err
				}
				break
			}
		}
	}
	return a.serveRoutedPlay(w, r, action, in, p, current)
}

// Only the latest position matters. Coalesce updates while a write is in
// flight and retry the latest snapshot without tying it to a client request.
func (a *App) checkpointPlaylist(p *routedPlay, id, holder string, moved bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.record.ID == "" || p.record.Pending || p.current != id || p.stopped {
		return
	}
	if !moved && p.saved == p.position && p.holder == holder && time.Since(p.savedAt) < 30*time.Second {
		return
	}
	p.holder = holder
	p.dirty = true
	if p.writing {
		return
	}
	p.writing = a.background.Start(func(ctx context.Context) {
		for {
			p.mu.Lock()
			if !p.dirty || p.stopped || ctx.Err() != nil {
				p.writing = false
				p.mu.Unlock()
				return
			}
			p.dirty = false
			p.mu.Unlock()
			call, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
			err := p.save(call, a.playStore())
			cancel()
			if err == nil {
				continue
			}
			p.mu.Lock()
			if errors.Is(err, core.ErrNotFound) || errors.Is(err, playstate.ErrDenied) {
				p.writing = false
				p.mu.Unlock()
				return
			}
			p.dirty = true
			p.mu.Unlock()
			select {
			case <-ctx.Done():
			case <-time.After(250 * time.Millisecond):
			}
		}
	})
}

func (l sessionLive) DetachLive(id string) bool {
	if l.app == nil || l.app.playStore() == nil || livetv.SessionRoute(id) == "" {
		return false
	}
	p, _ := l.app.routedPlay(id)
	return p != nil && p.snapshotRecord().ID != ""
}

// dropLive is a server's own clean-up of a channel. The record goes only if
// this boot holds it, and what another server's play reads is left alone.
func (a *App) dropLive(ctx context.Context, id string, in liveTVWorkRequest) error {
	store := a.playStore()
	p, current := a.routedPlay(id)
	var ended bool // by this clean-up, so there is an end to announce
	if p != nil {
		if rec := p.snapshotRecord(); rec.ID != "" {
			over, err := store.Retire(ctx, rec)
			if err != nil {
				return err
			}
			ended = over
		}
		a.forgetTune(p)
	}
	// What is still recorded plays on another server, or soon will.
	rec, err := store.Lookup(ctx, "live", id)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return err
	}
	if err == nil {
		if other, err := decodeLive(rec); err != nil || other.current == current {
			return err
		}
	}
	in.ID, in.Moved = current, !ended && (p != nil || err == nil)
	if a.liveSessionRemote(current) {
		_, err = sendLiveTVWorker[any](ctx, a, "stop", in)
	} else {
		_, err = a.liveTVControl(ctx, "stop", in)
	}
	return err
}

// Activity names a physical worker session, which may differ from both the
// original tune and broker alias. Stop the exact record we resolved, then
// send Stop directly to the worker named by the winning version.
func (a *App) stopOwnerLive(ctx context.Context, id string, viewer int64) (*routedPlay, error) {
	store := a.playStore()
	if store == nil || livetv.SessionRoute(id) == "" {
		return nil, nil
	}
	rec, err := store.Lookup(ctx, "live", id)
	if errors.Is(err, core.ErrNotFound) && viewer > 0 {
		records, e := store.List(ctx, "live", viewer, "")
		if e != nil {
			return nil, e
		}
		for _, candidate := range records {
			if p, e := decodeLive(candidate); e == nil && p.current == id {
				rec, err = candidate, nil
				break
			}
		}
	}
	for err == nil {
		p, e := decodeLive(rec)
		if e != nil {
			return nil, e
		}
		if err = store.Stop(ctx, rec); !errors.Is(err, playstate.ErrDenied) {
			if err != nil {
				return nil, err
			}
			if local, _ := a.routedPlay(rec.ID); local != nil {
				a.forgetTune(local)
			}
			return p, nil
		}
		rec, err = store.Lookup(ctx, "live", rec.ID)
	}
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil
	}
	return nil, err
}
