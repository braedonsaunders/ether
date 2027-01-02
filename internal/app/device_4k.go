package app

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/clientreg"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// viewerDeviceCaps lifts an Android phone's built-in 1080p ceiling when its
// viewer allowed 4K on it. Owner edits and quality rules still apply.
func (a *App) viewerDeviceCaps(u *core.User, caps core.ClientCaps) core.ClientCaps {
	if a == nil || a.safety == nil || u == nil {
		return caps
	}
	// The device list names a device by its playback ID, which carries the
	// protocol for every app but Plex's.
	if !a.safety.Device4KAllowed(u.ID, caps.ClientID, caps.App, frontend.PlaybackClientID(caps.Protocol, caps.ClientID)) {
		return caps
	}
	// An owner's edit for the whole app is a default, not an explicit limit,
	// so it needs its own check.
	if a.cfg != nil && transcode.PlaybackDefaultsForClient(caps, a.cfg.Read().Clients.Overrides).HeightLocked {
		return caps
	}
	return resolver.AllowPhone4K(caps)
}

func (s surfaceViewerPolicy) ViewerDeviceCaps(u *core.User, caps core.ClientCaps) core.ClientCaps {
	return s.app.viewerDeviceCaps(u, caps)
}

// viewerDevices4K lists the viewer's recently played phones that Ether holds
// at 1080p by default. A phone the owner already edited is left out.
func (a *App) viewerDevices4K(ctx context.Context, viewerID int64) (admin.Devices4K, error) {
	out := admin.Devices4K{Devices: []admin.Device4K{}}
	if a.safety == nil || a.db == nil {
		return out, nil
	}
	policy := a.safety.Get(viewerID)
	out.Locked = policy.Devices4KOff
	cfg := a.cfg.Read()
	for _, limit := range []int{cfg.Downloads.MaxHeight, policy.DownloadMaxHeight} {
		if limit > 0 && limit < 2160 && (out.DownloadMaxHeight == 0 || limit < out.DownloadMaxHeight) {
			out.DownloadMaxHeight = limit
		}
	}
	allowed := make(map[string]bool, len(policy.Devices4K))
	for _, id := range policy.Devices4K {
		allowed[id] = true
	}
	rows, err := a.db.QueryContext(ctx, `SELECT d.client_identifier,d.name,d.platform,p.device_match,p.model,p.product,d.last_seen FROM stats_device_registry d JOIN stats_plays p ON p.id=d.latest_play_id WHERE p.user_id=? AND d.last_seen>0 AND d.client_identifier<>'' ORDER BY d.last_seen DESC,d.id DESC LIMIT 50`, viewerID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	overrides := cfg.Clients.Overrides
	for rows.Next() {
		var id, name, platform, device, model, product string
		var seen int64
		if err := rows.Scan(&id, &name, &platform, &device, &model, &product, &seen); err != nil {
			return out, err
		}
		caps := core.ClientCaps{Product: product, Platform: platform, Device: device, DeviceName: name, Model: model}
		defaults := transcode.PlaybackDefaultsForClient(caps, overrides)
		if !resolver.PhoneHeldAt1080(caps) || defaults.HeightLocked || defaults.MaxHeight >= 2160 {
			continue
		}
		out.Devices = append(out.Devices, admin.Device4K{
			ID:       id,
			Name:     seenDeviceName(name, device, model, clientreg.Identity{Product: product, Platform: platform, Device: device, DeviceName: name, Model: model}),
			App:      product,
			LastSeen: time.Unix(seen, 0).UTC(),
			Allowed:  allowed[id],
		})
	}
	return out, rows.Err()
}

// setViewerDevice4K saves a viewer's choice for one of their own phones.
func (a *App) setViewerDevice4K(ctx context.Context, viewerID int64, id string, allow bool) error {
	if a.safety == nil {
		return core.ErrNotAvailable
	}
	if allow {
		list, err := a.viewerDevices4K(ctx, viewerID)
		if err != nil {
			return err
		}
		own := false
		for _, d := range list.Devices {
			own = own || d.ID == id
		}
		if !own {
			return admin.ErrUnknownDevice4K
		}
	}
	return a.safety.SetDevice4K(ctx, viewerID, id, allow)
}
