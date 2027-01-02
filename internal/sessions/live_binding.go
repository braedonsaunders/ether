package sessions

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterplayback/playstate"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// The broker's public ID aliases the live tune. Both use the same epoch,
// lease and Stop. The broker never opens a second source on restore.
type liveBrokerBinding struct {
	Public                          frontend.Session
	Grant, ClientID                 string
	Caps                            core.ClientCaps
	Direct                          *frontend.DirectLiveTarget
	BaseMaxHeight, KnownVideoHeight int
	Sequence                        uint64
	Plan                            json.RawMessage `json:",omitempty"`
}

func (b *Broker) bindLive(ctx context.Context, s *brokerSession, plan json.RawMessage) error {
	if b.deps.Plays == nil {
		return nil
	}
	backend, ok := b.deps.Live.(interface {
		BindLive(context.Context, string, string, json.RawMessage) error
	})
	if !ok {
		return nil
	}
	snap := liveBrokerBinding{Plan: plan, Public: s.public, Grant: s.grant, ClientID: s.clientID, Caps: s.caps, Direct: s.directLive, BaseMaxHeight: s.baseMaxHeight, KnownVideoHeight: s.knownVideoHeight, Sequence: s.sequence}
	raw, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	return backend.BindLive(ctx, s.playID, s.public.ID, raw)
}

func (b *Broker) restoreLiveBinding(ctx context.Context, id string, access *frontend.SessionAccess, grant, protocol string) error {
	for looked := 0; ; looked++ {
		err := b.restoreLiveRecord(ctx, id, access, grant, protocol)
		// The record moved while this looked at it: a last write of the old
		// server, or another server's claim. Look again.
		if errors.Is(err, errPlayMoved) && looked < 2 {
			continue
		}
		if errors.Is(err, playstate.ErrPending) {
			return errPlayPending
		}
		return err
	}
}

func (b *Broker) restoreLiveRecord(ctx context.Context, id string, access *frontend.SessionAccess, grant, protocol string) (result error) {
	store := b.deps.Plays
	if store == nil || b.deps.Live == nil {
		return core.ErrNotFound
	}
	ctx, watch := watchRestore(ctx)
	defer func() { result = watch.judge(ctx, result) }()
	rec, err := store.Lookup(ctx, "live", id)
	if err != nil {
		return err
	}
	if rec.Alias != id || id == "" {
		return core.ErrNotFound
	}
	watch.again = func(ctx context.Context) error {
		_, err := store.Lookup(ctx, "live", id)
		return err
	}
	var data struct{ Broker liveBrokerBinding }
	if json.Unmarshal(rec.Payload, &data) != nil {
		return core.ErrNotFound
	}
	snap := data.Broker
	pub := snap.Public
	if pub.ID != id || pub.ViewerID != rec.Viewer || snap.Grant == "" || snap.ClientID != rec.Device || protocol != "" && string(pub.Protocol) != protocol {
		return core.ErrUnauthorized
	}
	if access == nil {
		if subtle.ConstantTimeCompare([]byte(grant), []byte(snap.Grant)) != 1 {
			return core.ErrUnauthorized
		}
	} else {
		u, err := b.viewer(ctx, access.Viewer)
		if err != nil {
			return err
		}
		if access.Owner {
			if !u.IsOwner || u.Delegated {
				return core.ErrUnauthorized
			}
		} else if u.ID != rec.Viewer || access.Protocol != pub.Protocol || access.Device.ID == "" || access.Device.ID != pub.Device.ID {
			return core.ErrUnauthorized
		}
		if access.Item != 0 && access.Item != pub.Item {
			return core.ErrUnauthorized
		}
	}
	v, err := b.deps.ActiveViewer(ctx, rec.Viewer)
	if askAgain(err) {
		return err
	}
	if err != nil || v == nil || v.ID != rec.Viewer {
		return core.ErrUnauthorized
	}
	s := &brokerSession{public: pub, playID: rec.ID, live: true, grant: snap.Grant, clientID: snap.ClientID, caps: snap.Caps, directLive: snap.Direct, baseMaxHeight: snap.BaseMaxHeight, knownVideoHeight: snap.KnownVideoHeight, sequence: snap.Sequence}
	if snap.Direct != nil {
		s.public.LiveQualityUnavailable = true
	}
	if pub.Multiview != nil {
		s.multiviewGroup, s.multiviewTile = pub.Multiview.GroupID, pub.Multiview.Tile
	}
	if b.leaving() {
		if err = b.restoreRefusal(ctx, v, s); err != nil {
			return err
		}
		return errPlayPending
	}
	unlock, err := b.gates.Acquire(ctx, "broker/restore/"+id)
	if err != nil {
		return err
	}
	defer unlock()
	b.mu.Lock()
	present := b.sessions[id] != nil
	b.mu.Unlock()
	if present {
		return nil
	}
	latest, err := store.Wait(ctx, rec)
	if err != nil {
		return movedSince(ctx, store, rec, err)
	}
	if latest.Pending {
		return playstate.ErrPending
	}
	rec, err = store.Claim(ctx, latest)
	if err != nil {
		return b.claimError(ctx, latest, err)
	}
	defer func() {
		if result != nil {
			op, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			defer cancel()
			_ = store.Yield(op, rec)
		}
	}()
	if err = b.restoreRefusal(ctx, v, s); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || len(b.sessions) >= 4096 {
		return core.ErrNotAvailable
	}
	if b.sessions[id] == nil {
		b.sessions[id] = s
	}
	return nil
}

// SaveLivePlan adds the frontend's projection to the existing sealed binding.
func (b *Broker) SaveLivePlan(ctx context.Context, id string, raw []byte) error {
	if b.deps.Plays == nil {
		return nil
	}
	b.mu.Lock()
	s := b.sessions[id]
	if s == nil || !s.live {
		b.mu.Unlock()
		return core.ErrNotFound
	}
	copy := *s
	b.mu.Unlock()
	return b.bindLive(ctx, &copy, raw)
}

func (b *Broker) LivePlan(ctx context.Context, id, grant string, viewer int64, device string) ([]byte, error) {
	if b.deps.Plays == nil || id == "" {
		return nil, core.ErrNotFound
	}
	rec, err := b.deps.Plays.Lookup(ctx, "live", id)
	if err != nil {
		return nil, err
	}
	var data struct{ Broker liveBrokerBinding }
	if rec.Alias != id || json.Unmarshal(rec.Payload, &data) != nil || len(data.Broker.Plan) == 0 {
		return nil, core.ErrNotFound
	}
	s := data.Broker
	if s.Public.ID != id || s.Public.ViewerID != rec.Viewer || s.Public.Protocol != "vela" {
		return nil, core.ErrNotFound
	}
	if viewer != 0 {
		if viewer != rec.Viewer || device == "" || device != s.Public.Device.ID {
			return nil, core.ErrUnauthorized
		}
	} else if grant == "" || subtle.ConstantTimeCompare([]byte(grant), []byte(s.Grant)) != 1 {
		return nil, core.ErrUnauthorized
	}
	return s.Plan, nil
}

// Called under the broker lock during shutdown. Do not remove the alias or
// stop a remote input that the next coordinator can still use.
func (b *Broker) detachLive(id string) bool {
	backend, ok := b.deps.Live.(interface{ DetachLive(string) bool })
	return ok && b.deps.Plays != nil && backend.DetachLive(id)
}
