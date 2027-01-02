package sessions

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterplayback/playstate"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type filmOutput interface {
	FilmOutput(context.Context, string, string) (core.HLSRequest, int64, error)
	SupersedeFilm(context.Context, string, string, int64) error
}
type filmBinding struct {
	Generation int64
	neutralBinding
	Release, Revision                      string
	Request                                core.HLSRequest
	Variants                               []core.QualityVariant
	FixedVelaRung                          string
	StableTSOpening, SeekableTextSubtitles bool
	SelectedSubtitle                       *int
	AdaptiveMaxBitrate                     int
	Adapter                                json.RawMessage
}

func filmProtocol(protocol string) bool {
	switch protocol {
	case "jellyfin", "emby", "vela", "silo":
		return true
	}
	return false
}

type resourceKey struct{}

func filmResource(ctx context.Context, path string) context.Context {
	if n, ok := transcode.ParseSegmentName(path); ok && n >= 0 {
		return context.WithValue(ctx, resourceKey{}, n)
	}
	return ctx
}

func (b *Broker) saveFilm(ctx context.Context, id string, ps *core.PlaySession, q core.HLSRequest, hs core.HLSSession) error {
	store := b.deps.Plays
	if store == nil || ps == nil {
		return nil
	}
	b.mu.Lock()
	s := b.sessions[id]
	if s == nil || s.live || (!filmProtocol(string(s.public.Protocol)) && !(s.public.Protocol == "plex" && s.adapterPlan != nil)) || (!store.Enabled() && s.playRecord.Epoch == 0) || s.distributed {
		b.mu.Unlock()
		return nil
	}
	snapshot := s.snapshotBinding()
	p := s.playRecord
	began := s.began
	adapter := s.adapterPlan
	adaptiveMax := s.adaptiveMaxBitrate
	b.mu.Unlock()
	var generation int64
	if ownsDistributed(b.deps.DistributedHLS, id) {
		worker, ok := b.deps.DistributedHLS.(filmOutput)
		if !ok {
			return nil
		}
		output, gen, err := worker.FilmOutput(ctx, id, ps.ID)
		if err != nil {
			return err
		}
		generation = gen
		q.MediaGeneration, q.Ramp, q.Resume = output.MediaGeneration, output.Ramp, output.Resume
	}
	binding, ok := b.bindings.Get(id)
	if !ok {
		return core.ErrNotAvailable
	}
	snapshot.Binding = *binding
	snapshot.Public.Media = nil
	snapshot.Binding.Info = core.MediaInfo{}
	q.InputHeaders = nil
	q.InputLease, q.InputURL, q.Info = nil, "", core.MediaInfo{}
	if gen, ok := hs.(interface{ HLSMediaGeneration() string }); ok {
		q.MediaGeneration = gen.HLSMediaGeneration()
	}
	if p.Epoch == 0 {
		p = playstate.PlayRecord{Kind: string(snapshot.Public.Protocol), ID: id, Viewer: snapshot.Public.ViewerID, Device: snapshot.Public.Device.ID}
		if p.Kind == "plex" {
			p.Alias = rand.Text()
		}
	}
	if p.Kind == "plex" && !began.IsZero() {
		// The play's latest opening dates its record.
		p.Alias, p.Age = rand.Text(), b.deps.Now().Sub(began)
	}
	var err error
	p.Payload, err = json.Marshal(filmBinding{Generation: generation, neutralBinding: snapshot, Release: ps.SourceReleaseID(), Revision: sourceRevision(ps), Request: q, Variants: q.QualityVariants, FixedVelaRung: q.FixedVelaRung, StableTSOpening: q.StableTSOpening, SeekableTextSubtitles: q.SeekableTextSubtitles, SelectedSubtitle: q.SelectedSubtitle, Adapter: adapter, AdaptiveMaxBitrate: adaptiveMax})
	if err != nil {
		return err
	}
	p, err = store.Save(ctx, p)
	if err != nil {
		return err
	}
	p.Payload = nil
	b.mu.Lock()
	if b.sessions[id] == s {
		s.playRecord = p
		b.mu.Unlock()
		return nil
	}
	b.mu.Unlock()
	_, _ = store.Retire(context.WithoutCancel(ctx), p)
	return core.ErrNotFound
}

func (b *Broker) restoreFilm(ctx context.Context, id string, access *frontend.SessionAccess, grant, protocol string) (result error) {
	store := b.deps.Plays
	if store == nil || !filmProtocol(protocol) && protocol != "plex" {
		return core.ErrNotFound
	}
	unlock, err := b.gates.Acquire(ctx, "broker/restore/"+id)
	if err != nil {
		return err
	}
	defer unlock()
	b.mu.Lock()
	present := b.sessions[id] != nil && !b.closed
	b.mu.Unlock()
	if present {
		return nil
	}
	ctx, watch := watchRestore(ctx)
	// Judged last, after what a failed restore gives back.
	defer func() { result = watch.judge(ctx, result) }()
	p, err := store.Lookup(ctx, protocol, id)
	if err != nil {
		return err
	}
	// Only Plex media carries an opening. Its reports and commands go to the
	// owner or, without one, neither resume nor fail here.
	opening, opened := ctx.Value(plexOpeningKey{}).(plexOpening)
	if protocol == "plex" && !opened {
		return core.ErrNotFound
	}
	watch.again = func(ctx context.Context) error {
		_, err := store.Lookup(ctx, protocol, id)
		return err
	}
	defer func() {
		if result != nil && !errors.Is(result, playstate.ErrPending) && b.deps.Logger != nil {
			b.deps.Logger.Warn("restore film", "session", id, "error", result)
		}
	}()
	var snap filmBinding
	if json.Unmarshal(p.Payload, &snap) != nil || snap.Version != 1 {
		return core.ErrNotAvailable
	}
	s := snap.session()
	s.adapterPlan = snap.Adapter
	pub := s.public
	client := clientKey(pub.Protocol, pub.Device)
	if protocol == "plex" {
		// Plex admits its own source with the raw device ID. Compare the
		// exact opening and credentials authorized by the adapter before claiming.
		var plan frontend.FilmPlan
		if opening.film.Alias != p.Alias || json.Unmarshal(snap.Adapter, &plan) != nil || plan != opening.film.FilmPlan {
			return core.ErrUnauthorized
		}
		client = pub.Device.ID
		s.caps.RestartRangeStart = opening.start
	}
	if pub.ID != id || string(pub.Protocol) != protocol || pub.ViewerID != p.Viewer || pub.Device.ID != p.Device || s.grant == "" || snap.Binding.ID != id || snap.Binding.PlayID != s.playID || snap.Binding.Key != pub.Item || s.clientID != client {
		return core.ErrUnauthorized
	}
	if access != nil {
		v, e := b.viewer(ctx, access.Viewer)
		if e != nil {
			return e
		}
		if access.Owner {
			if !v.IsOwner || v.Delegated {
				return core.ErrUnauthorized
			}
		} else if v.ID != p.Viewer || access.Protocol != pub.Protocol || p.Device == "" || access.Device.ID != p.Device {
			return core.ErrUnauthorized
		}
		if access.Item != 0 && access.Item != pub.Item {
			return core.ErrUnauthorized
		}
	} else if subtle.ConstantTimeCompare([]byte(grant), []byte(s.grant)) != 1 {
		return core.ErrUnauthorized
	}
	viewer, err := b.deps.ActiveViewer(ctx, p.Viewer)
	if askAgain(err) {
		return err
	}
	if err != nil || viewer == nil {
		return core.ErrUnauthorized
	}
	if err = b.restoreRefusal(ctx, viewer, s); err != nil {
		return err
	}
	// Told only to who may have it: another server's lease still runs, or
	// this one is on its way out.
	if p.Pending || b.leaving() {
		return errPlayPending
	}
	claimed, err := store.Claim(ctx, p)
	if err != nil {
		return b.claimError(ctx, p, err)
	}
	p = claimed
	defer func(claim playstate.PlayRecord) {
		if result != nil {
			op, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			defer cancel()
			_ = store.Yield(op, claim)
		}
	}(p)
	playback, ok := b.deps.Playback.(core.SurfaceScopedPlayback)
	if !ok || snap.Release == "" || snap.Revision == "" {
		return core.ErrNotAvailable
	}
	b.stampViewerTranscoding(viewer, &s.caps)
	s.caps.RestartSourceID = s.playID
	ps, err := b.reopenFilm(ctx, playback, viewer, pub, s.caps, snap.Release)
	if err != nil {
		return err
	}
	if ps == nil {
		return core.ErrNotAvailable
	}
	defer func() {
		if result != nil {
			b.deps.Playback.Stop(ps.ID)
		}
	}()
	if ps.SourceReleaseID() != snap.Release || sourceRevision(ps) != snap.Revision || !playback.MarkSurfaceOpened(ps.ID) {
		return core.ErrNotAvailable
	}
	if s.sourcePinned {
		pins, ok := b.deps.Playback.(core.PlaybackRevisionPin)
		if !ok {
			return core.ErrNotAvailable
		}
		if err = pins.PinSourceRevision(ctx, ps.ID, snap.Revision); err != nil {
			return err
		}
	}
	if snap.Generation != 0 {
		worker, ok := b.deps.DistributedHLS.(filmOutput)
		if !ok || !store.Current(ctx, p) {
			return core.ErrNotAvailable
		}
		if err = worker.SupersedeFilm(ctx, id, s.playID, snap.Generation); err != nil {
			return err
		}
		snap.Generation = 0
	}
	s.playID, s.public.Media, snap.Binding.PlayID = ps.ID, &ps.Info, ps.ID
	s.caps.RestartSourceID = ""
	s.adaptiveHLS, s.adaptiveMaxBitrate, s.fixedQualityRung = snap.Request.AdaptiveHLS, snap.AdaptiveMaxBitrate, snap.FixedVelaRung
	snap.Binding.Info = ps.Info
	if s.format != frontend.StreamDirect {
		q := snap.Request
		q.QualityVariants, q.FixedVelaRung, q.StableTSOpening = snap.Variants, snap.FixedVelaRung, snap.StableTSOpening
		q.SelectedSubtitle, q.SeekableTextSubtitles = snap.SelectedSubtitle, snap.SeekableTextSubtitles
		q.ReplaySource = snap.Revision
		// The player holds the init of whichever encoder wrote its first piece.
		q.InitElsewhere = true
		if q.Decision.EncodesVideo(ps.Info) && b.videoOff(s.caps) {
			return core.ErrUnauthorized
		}
		if q.SessionID != id || b.deps.Transcoder == nil {
			return core.ErrNotAvailable
		}
		q.Info, q.InputURL, q.ActivitySourceID = ps.Info, b.deps.Playback.InputURL(ps.ID), ps.ID
		if n, ok := ctx.Value(resourceKey{}).(int); ok {
			q.RestartSegment = &n
		}
		// This server encodes it from here on, whatever it still learns of an
		// earlier execution of the play.
		if fb, ok := b.deps.DistributedHLS.(distributedLocalFallback); ok {
			fb.AbandonForLocalFallback(id)
		}
		q.InputLease, err = b.mintEncoderInput(ctx, ps.ID)
		if err != nil {
			return err
		}
		hs, err := b.deps.Transcoder.StartHLS(ctx, q)
		if err != nil || hs == nil {
			if q.InputLease != nil {
				q.InputLease.SealInput()
			}
			if err != nil {
				return err
			}
			return core.ErrNotAvailable
		}
		defer func() {
			if result != nil {
				b.transcodeStop(id)
			}
		}()
	}
	snap.PlayID = ps.ID
	snap.Binding.Info = core.MediaInfo{}
	p.Payload, err = json.Marshal(snap)
	if err != nil {
		return err
	}
	p, err = store.Save(ctx, p)
	if err != nil {
		return err
	}
	snap.Binding.Info = ps.Info
	if err = b.cluster.store.updateSource(ctx, pub, ps.ID, *viewer, b.deps.Now()); err != nil {
		return err
	}
	p.Payload = nil
	s.playRecord = p
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.sessions[id] != nil || len(b.sessions) >= 4096 {
		return core.ErrNotAvailable
	}
	b.sessions[id] = s
	b.bindings.Put(&snap.Binding)
	b.owners.BindFor(s.ownerSurface(), p.Viewer, s.clientID, pub.Item, s.playbackID, ps.ID, true, b.deps.Now())
	lease := b.sourceLeases[ps.ID]
	if lease == nil {
		lease = &sourceLease{}
		b.sourceLeases[ps.ID] = lease
	}
	lease.sessions++
	lease.owned = true
	return nil
}

// reopenFilm opens a film's release the way its plan first did. The key says
// which way: the viewer's own files, plugin items and finished recordings are
// not in the catalogue, and their source checks the viewer's access again.
func (b *Broker) reopenFilm(ctx context.Context, playback core.SurfaceScopedPlayback, viewer *core.Viewer, pub frontend.Session, caps core.ClientCaps, release string) (*core.PlaySession, error) {
	plex := pub.Protocol == "plex"
	if !b.isKindKey(pub.Item) || b.deps.KindSource == nil {
		if !plex {
			return b.prepareSurface(ctx, playback, viewer, pub.Item, caps, release, true)
		}
		// Parts and timelines look up the device's source without a variant
		// suffix. Use Plex's ordinary exact admission to preserve that identity.
		exact, ok := b.deps.Playback.(core.ExactVariantPlayback)
		if !ok {
			return nil, core.ErrNotAvailable
		}
		return exact.PrepareExactVariant(ctx, viewer, pub.Item, caps, release)
	}
	kinds, ok := b.deps.Playback.(core.KindPlayback)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	ctx = core.WithSearchClient(core.WithLiveApp(ctx, string(pub.Protocol)), caps.ClientID)
	in, err := b.deps.KindSource(ctx, viewer, pub.Item)
	if err != nil {
		return nil, err
	}
	if in == nil || in.Title == nil || in.Title.Key != pub.Item || b.titleUnreleased(ctx, in.Title) {
		return nil, core.ErrNotFound
	}
	ctx = core.WithKindStereoPolicy(ctx, core.KindStereoPolicy{Client: caps})
	if in.AwaitSource != nil {
		if ctx, err = in.AwaitSource(ctx); err != nil {
			return nil, err
		}
	}
	// Plex's own admission of these has no variant suffix either.
	in.PreferSourceID, in.Exact, in.DeferSupersession = release, true, !plex
	return kinds.PrepareKind(ctx, viewer, *in, caps)
}

// The adapter owns its client plan, the broker owns the sealed record.
// Keep the adapter's state across stream changes and re-seal both together.
func (s surface) KeepsPlay(id string) bool {
	b, ok := s.broker.(*Broker)
	if !ok || b.deps.Plays == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	live := b.sessions[id]
	return live != nil && live.public.Protocol == s.protocol && (live.playRecord.Epoch > 0 || live.live && b.deps.Plays.Enabled())
}
func (s surface) SavePlayPlan(ctx context.Context, id string, raw []byte) error {
	b, ok := s.broker.(*Broker)
	if !ok || b.deps.Plays == nil {
		return nil
	}
	b.mu.Lock()
	live := b.sessions[id]
	if live != nil && live.live && live.public.Protocol == s.protocol {
		b.mu.Unlock()
		if plans, ok := any(b).(interface {
			SaveLivePlan(context.Context, string, []byte) error
		}); ok {
			return plans.SaveLivePlan(ctx, id, raw)
		}
		return nil
	}
	if live == nil || live.public.Protocol != s.protocol || live.playRecord.Epoch == 0 {
		b.mu.Unlock()
		return core.ErrNotFound
	}
	p := live.playRecord
	b.mu.Unlock()
	unlock, err := b.gates.Acquire(ctx, ownerGateKey(p.Viewer, clientKey(s.protocol, frontend.Device{ID: p.Device})))
	if err != nil {
		return err
	}
	defer unlock()
	p, ok = b.deps.Plays.Newest(string(s.protocol), id)
	var binding filmBinding
	if !ok || json.Unmarshal(p.Payload, &binding) != nil {
		return core.ErrNotAvailable
	}
	binding.Adapter = raw
	p.Payload, err = json.Marshal(binding)
	if err != nil {
		return err
	}
	p, err = b.deps.Plays.Save(ctx, p)
	if err != nil {
		return err
	}
	p.Payload = nil
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sessions[id] != live {
		return core.ErrNotFound
	}
	live.playRecord = p
	live.adapterPlan = raw
	return nil
}

// Only return a sealed plan to the adapter for the surface that wrote it.
// A media URL must match the original grant. The adapter additionally checks
// the login family before installing anything or opening an input.
func (s surface) PlayPlan(ctx context.Context, id, grant string, viewer int64, device string) ([]byte, error) {
	b, ok := s.broker.(*Broker)
	if !ok || b.deps.Plays == nil {
		return nil, core.ErrNotFound
	}
	p, err := b.deps.Plays.Lookup(ctx, string(s.protocol), id)
	if err == core.ErrNotFound {
		if plans, ok := any(b).(interface {
			LivePlan(context.Context, string, string, int64, string) ([]byte, error)
		}); ok {
			return plans.LivePlan(ctx, id, grant, viewer, device)
		}
	}
	if err != nil {
		return nil, err
	}
	var snap filmBinding
	if json.Unmarshal(p.Payload, &snap) != nil || snap.Public.ID != id {
		return nil, core.ErrNotAvailable
	}
	if viewer != 0 {
		if viewer != p.Viewer || device == "" || device != p.Device {
			return nil, core.ErrUnauthorized
		}
	} else if grant == "" || subtle.ConstantTimeCompare([]byte(grant), []byte(snap.Grant)) != 1 {
		return nil, core.ErrUnauthorized
	}
	return snap.Adapter, nil
}

// An explicit end can arrive at any door, even during a failed opening.
// Authenticate against the sealed binding without acquiring a source.
func (b *Broker) stopUnloadedFilm(ctx context.Context, a frontend.SessionAccess, id string, t *frontend.Timeline) (bool, error) {
	// Stopping from the record alone, whatever its epoch, is the viewer's.
	store := b.deps.Plays
	if !frontend.IsByViewer(ctx) || store == nil || !filmProtocol(string(a.Protocol)) && a.Protocol != "plex" {
		return false, nil
	}
	b.mu.Lock()
	local := b.sessions[id]
	var own playstate.PlayRecord
	if local != nil {
		own = local.playRecord
	}
	b.mu.Unlock()
	if local != nil && (own.Epoch == 0 || store.Readable(ctx, own)) {
		return false, nil
	}
	p, err := store.Lookup(ctx, string(a.Protocol), id)
	if err == core.ErrNotFound {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	v, err := b.viewer(ctx, a.Viewer)
	if err != nil {
		return true, err
	}
	var snap filmBinding
	if json.Unmarshal(p.Payload, &snap) != nil || snap.Public.ID != id || snap.Public.Protocol != a.Protocol || snap.Public.ViewerID != p.Viewer || snap.Public.Device.ID != p.Device {
		return true, core.ErrUnauthorized
	}
	if a.Owner {
		if !v.IsOwner || v.Delegated {
			return true, core.ErrUnauthorized
		}
	} else if v.ID != p.Viewer || a.Device.ID == "" || a.Device.ID != p.Device {
		return true, core.ErrUnauthorized
	}
	if a.Item != 0 && a.Item != snap.Public.Item {
		return true, core.ErrUnauthorized
	}
	if err = store.Stop(ctx, p); err != nil {
		return true, err
	}
	if t != nil && !a.Owner && !t.SuppressWatch && !t.SourceError && !t.DecoderError && !mediaBrowserStopWithoutProgress(a.Protocol, *t) && (t.Position > 0 || t.Duration > 0) && b.currentMediaPolicy(ctx, v, snap.session()) {
		return true, b.recordItemTimeline(ctx, a, v, id, snap.Public.Item, t)
	}
	return true, nil
}

// playMoved says that this server no longer serves the play: another one has
// taken it over, or may at any moment. Only the viewer can stop it then. For a
// film held here it takes an answer to say so: a database that is slow or
// silent moves nothing.
func (b *Broker) playMoved(ctx context.Context, protocol frontend.Protocol, id string) bool {
	store := b.deps.Plays
	if store == nil {
		return false
	}
	b.mu.Lock()
	local := b.sessions[id]
	var own playstate.PlayRecord
	var live bool
	if local != nil {
		own, live = local.playRecord, local.live
	}
	b.mu.Unlock()
	if live {
		return b.channelElsewhere(ctx, id)
	}
	if local != nil {
		if own.Epoch == 0 {
			return false
		}
		if store.Draining() || store.Lost(own) {
			return true
		}
		p, err := store.Lookup(ctx, string(protocol), id)
		return err == nil && (p.Pending || p.Epoch != own.Epoch)
	}
	for _, kind := range []string{string(protocol), "live"} {
		if _, err := store.Lookup(ctx, kind, id); !errors.Is(err, core.ErrNotFound) {
			return true
		}
	}
	return false
}

// titleMoved is playMoved where only the title is known.
func (b *Broker) titleMoved(ctx context.Context, protocol frontend.Protocol, viewer int64, device string, item core.RatingKey) bool {
	store := b.deps.Plays
	if store == nil {
		return false
	}
	records, err := store.List(ctx, string(protocol), viewer, device)
	if err != nil {
		return true
	}
	for _, p := range records {
		var snap filmBinding
		if json.Unmarshal(p.Payload, &snap) == nil && snap.Public.Item == item && (store.Draining() || !store.Owns(p)) {
			return true
		}
	}
	return false
}

// channelElsewhere is playMoved for a channel. Its broker session carries no
// record of its own: the channel's record says who has it.
func (b *Broker) channelElsewhere(ctx context.Context, id string) bool {
	store := b.deps.Plays
	if store == nil {
		return false
	}
	p, err := store.Lookup(ctx, "live", id)
	if errors.Is(err, core.ErrNotFound) {
		return false
	}
	return err != nil || store.Draining() || !store.Readable(ctx, p)
}

type explicitStop struct{}

// A successful renewal batch found a successor or a tombstone. This is the one
// place where this boot drops what another server has (films, Plex, channels),
// before any timer of its own can speak for it. A late callback must never stop
// a newly opened source.
func (b *Broker) detachLostFilms(ctx context.Context) {
	if b.deps.Plays == nil {
		return
	}
	b.mu.Lock()
	var lost []brokerSession
	for _, s := range b.sessions {
		if s.live || s.playRecord.Epoch > 0 && b.deps.Plays.Lost(s.playRecord) {
			lost = append(lost, *s)
		}
	}
	b.mu.Unlock()
	for i := range lost {
		s := &lost[i]
		// A channel's session has no record of its own to have lost.
		if s.live {
			p, err := b.deps.Plays.Lookup(ctx, "live", s.public.ID)
			if err != nil || b.deps.Plays.Owns(p) {
				continue
			}
		}
		unlock, err := b.gates.Acquire(ctx, ownerGateKey(s.public.ViewerID, s.clientID))
		if err != nil {
			return
		}
		b.mu.Lock()
		current := b.sessions[s.public.ID]
		same := current != nil && current.playID == s.playID && current.playRecord.Epoch == s.playRecord.Epoch
		b.mu.Unlock()
		if same {
			if err = b.stopSessionLocked(ctx, s, !ownsDistributed(b.deps.DistributedHLS, s.public.ID)); err != nil && b.deps.OnEventError != nil {
				b.deps.OnEventError(err)
			}
		}
		unlock()
	}
}

// ResumeFile is only for a named original-file request. Listings must
// never open a source, even when an old directory row is still visible.
func (s surface) ResumeFile(ctx context.Context, a frontend.SessionAccess, id string, item core.RatingKey) (frontend.Session, error) {
	b, ok := s.broker.(*Broker)
	if !ok || b.deps.Plays == nil || a.Protocol != s.protocol || !b.maybeSessionID(id, a.Protocol) {
		return frontend.Session{}, core.ErrNotFound
	}
	ctx, watch := watchRestore(ctx)
	p, err := b.deps.Plays.Lookup(ctx, string(a.Protocol), id)
	if err != nil {
		return frontend.Session{}, watch.judge(ctx, err)
	}
	var snap filmBinding
	if a.Viewer == nil || a.Viewer.ID != p.Viewer || a.Device.ID == "" || a.Device.ID != p.Device || json.Unmarshal(p.Payload, &snap) != nil || snap.Public.StaticRead || snap.Format != frontend.StreamDirect || snap.Public.Item != item {
		return frontend.Session{}, core.ErrNotFound
	}
	a.Item = item
	if err = b.restoreFilm(ctx, id, &a, "", p.Kind); err != nil {
		return frontend.Session{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if current := b.sessions[id]; current != nil && current.format == frontend.StreamDirect && current.public.ViewerID == p.Viewer && current.public.Item == item && current.public.Device.ID == p.Device {
		return current.public, nil
	}
	return frontend.Session{}, core.ErrNotFound
}
