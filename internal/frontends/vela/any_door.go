package vela

import (
	"context"
	"encoding/json"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type planKeeper interface {
	KeepsPlay(string) bool
	SavePlayPlan(context.Context, string, []byte) error
	PlayPlan(context.Context, string, string, int64, string) ([]byte, error)
}

type hopKeeper interface {
	HopGrant(context.Context, string, string) string
}

type keptPlan struct {
	Scope, Device, ChannelID, TitleID, Handle, ReleaseName, Origin string
	Viewer                                                         int64
	Item                                                           frontend.RatingKey
	Client                                                         client
	Caps                                                           frontend.ClientCaps
	CanBurn, CanHandoff, Adaptive                                  bool
	Rungs                                                          map[string]string
	Media                                                          frontend.MediaInfo
	Plan                                                           object
	Source, Seek, Revision, Cursor, Sequence                       uint64
	Position                                                       time.Duration
}

func (i *instance) keepPlan(ctx context.Context, s *playSession) error {
	keeper, ok := i.host.Sessions.(planKeeper)
	if !ok || !keeper.KeepsPlay(s.id) {
		return nil
	}
	s.mu.Lock()
	if !s.ended.IsZero() {
		s.mu.Unlock()
		return nil
	}
	data, err := json.Marshal(keptPlan{Scope: s.scope, ChannelID: s.channelID, Device: s.device, Viewer: s.viewer, TitleID: s.titleID, Item: s.item, Client: s.client, Caps: s.declaredCaps, CanBurn: s.canBurn, CanHandoff: s.canHandoff, Adaptive: s.adaptiveOffered, Rungs: s.qualityRungs, Media: s.media, Handle: s.active.handle, ReleaseName: s.active.releaseName, Origin: s.active.sourceOrigin, Plan: s.plan, Source: s.source, Seek: s.seek, Revision: s.revision, Cursor: s.cursor, Sequence: s.sequence, Position: s.position})
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return keeper.SavePlayPlan(ctx, s.id, data)
}

// A plan contains typed lists of paths and tracks. Restore their concrete
// type so commands can select them just as on the opening server.
func planObjects(v any) any {
	switch x := v.(type) {
	case object:
		for k, c := range x {
			x[k] = planObjects(c)
		}
	case []any:
		out := make([]object, 0, len(x))
		for _, item := range x {
			o, ok := item.(object)
			if !ok {
				return x
			}
			out = append(out, planObjects(o).(object))
		}
		return out
	}
	return v
}

func (i *instance) resumePlan(ctx context.Context, id, grant string, viewer int64, device, scope string) *playSession {
	keeper, ok := i.host.Sessions.(planKeeper)
	scopes, valid := i.host.Identity.(frontend.GrantScopes)
	if !ok || !valid {
		return nil
	}
	data, err := keeper.PlayPlan(ctx, id, grant, viewer, device)
	var p keptPlan
	if err != nil || json.Unmarshal(data, &p) != nil || p.Scope == "" || p.Plan == nil || scope != "" && scope != p.Scope {
		return nil
	}
	dev := frontend.Device{ID: p.Device}
	v, err := scopes.GrantScopeCurrent(ctx, p.Scope, dev)
	if err != nil || v == nil || v.ID != p.Viewer {
		return nil
	}
	s := &playSession{id: id, channelID: p.ChannelID, item: p.Item, titleID: p.TitleID, client: p.Client, declaredCaps: p.Caps, active: activeVersion{handle: p.Handle, releaseName: p.ReleaseName, sourceOrigin: p.Origin, media: p.Media}, scope: p.Scope, device: p.Device, viewer: p.Viewer, accessViewer: v, accessDevice: dev, canBurn: p.CanBurn, canHandoff: p.CanHandoff, mse: p.Client.MSE, media: p.Media, adaptiveOffered: p.Adaptive, qualityRungs: p.Rungs, plan: planObjects(p.Plan).(object), source: p.Source, seek: p.Seek, revision: p.Revision, cursor: p.Cursor, sequence: p.Sequence, position: p.Position, signal: make(chan struct{}), lastPlanEvent: time.Now()}
	s.noteActivity()
	i.mu.Lock()
	if current := i.sessions[id]; current != nil {
		i.mu.Unlock()
		return current
	}
	if i.sessions == nil {
		i.sessions = make(map[string]*playSession)
	}
	i.sessions[id] = s
	i.mu.Unlock()
	i.watchSession(v, dev, id, p.Scope, s)
	return s
}
