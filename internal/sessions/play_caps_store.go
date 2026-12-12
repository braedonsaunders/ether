package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A device's declared playback caps decide what a detail page warms
// (WarmDetail) and plans (DetailPlan). Kept only in memory, every restart
// left each device's first detail page with no warm-up until it played
// again; Emby, which has no inferred-caps fallback, never warmed at all.
// The declaration is stored per viewer, surface and device with the same
// playCapsTTL, and read back when memory has none.
func init() {
	store.Register("sessions_play_caps", 1, `CREATE TABLE sessions_play_caps (
		viewer_id BIGINT NOT NULL,
		protocol TEXT NOT NULL,
		device_id TEXT NOT NULL,
		caps TEXT NOT NULL,
		updated_at BIGINT NOT NULL,
		PRIMARY KEY (viewer_id, protocol, device_id)
	);
	CREATE INDEX sessions_play_caps_updated ON sessions_play_caps(updated_at);`)
	store.Register("sessions_play_caps", 2, `ALTER TABLE sessions_play_caps ADD COLUMN failed_video TEXT NOT NULL DEFAULT '{}';`)
	store.RegisterViewerTable("sessions_play_caps", "sessions_play_caps", "viewer_id", store.ViewerMergeMove, "protocol", "device_id")
}

// playCapsRewrite bounds how stale the stored declaration's time may be
// while the same declaration keeps arriving; a changed one is written at
// once. Reads apply playCapsTTL to the stored time.
const playCapsRewrite = time.Hour

// maxStoredPlayCaps bounds one stored declaration.
const maxStoredPlayCaps = 64 << 10

// storedPlayCaps is the declaration with the fields ClientCaps keeps out of
// JSON, so a stored declaration profiles exactly like the remembered one.
type storedPlayCaps struct {
	Caps                      core.ClientCaps        `json:"caps"`
	StaticRead                bool                   `json:"staticRead,omitempty"`
	DVProfilesForced          bool                   `json:"dvProfilesForced,omitempty"`
	ForcedOverrideApplied     bool                   `json:"forcedOverrideApplied,omitempty"`
	OwnerPlayback             core.OwnerPlaybackCaps `json:"ownerPlayback"`
	BroadcastBitrateKbps      int                    `json:"broadcastBitrateKbps,omitempty"`
	BroadcastExclude          []string               `json:"broadcastExclude,omitempty"`
	BroadcastReadyRelease     string                 `json:"broadcastReadyRelease,omitempty"`
	NativeBrowserLiveHLS      bool                   `json:"nativeBrowserLiveHLS,omitempty"`
	MaxHeightSource           string                 `json:"maxHeightSource,omitempty"`
	DeviceMaxHeight           int                    `json:"deviceMaxHeight,omitempty"`
	DeviceMaxHeightCaptured   bool                   `json:"deviceMaxHeightCaptured,omitempty"`
	QualityRuleMaxHeight      int                    `json:"qualityRuleMaxHeight,omitempty"`
	QualityRuleMaxBitrateKbps int                    `json:"qualityRuleMaxBitrateKbps,omitempty"`
	UploadBudgetCapKbps       int                    `json:"uploadBudgetCapKbps,omitempty"`
}

func packPlayCaps(c core.ClientCaps) storedPlayCaps {
	return storedPlayCaps{Caps: c, StaticRead: c.StaticRead, DVProfilesForced: c.DVProfilesForced, ForcedOverrideApplied: c.ForcedOverrideApplied,
		OwnerPlayback: c.OwnerPlayback, BroadcastBitrateKbps: c.BroadcastBitrateKbps, BroadcastExclude: c.BroadcastExclude, BroadcastReadyRelease: c.BroadcastReadyRelease,
		NativeBrowserLiveHLS: c.NativeBrowserLiveHLS, MaxHeightSource: c.MaxHeightSource, DeviceMaxHeight: c.DeviceMaxHeight, DeviceMaxHeightCaptured: c.DeviceMaxHeightCaptured,
		QualityRuleMaxHeight: c.QualityRuleMaxHeight, QualityRuleMaxBitrateKbps: c.QualityRuleMaxBitrateKbps, UploadBudgetCapKbps: c.UploadBudgetCapKbps}
}

func (s storedPlayCaps) unpack() core.ClientCaps {
	c := s.Caps
	c.StaticRead, c.DVProfilesForced, c.ForcedOverrideApplied = s.StaticRead, s.DVProfilesForced, s.ForcedOverrideApplied
	c.OwnerPlayback = s.OwnerPlayback
	c.BroadcastBitrateKbps, c.BroadcastExclude, c.BroadcastReadyRelease = s.BroadcastBitrateKbps, s.BroadcastExclude, s.BroadcastReadyRelease
	c.NativeBrowserLiveHLS, c.MaxHeightSource = s.NativeBrowserLiveHLS, s.MaxHeightSource
	c.DeviceMaxHeight, c.DeviceMaxHeightCaptured = s.DeviceMaxHeight, s.DeviceMaxHeightCaptured
	c.QualityRuleMaxHeight, c.QualityRuleMaxBitrateKbps, c.UploadBudgetCapKbps = s.QualityRuleMaxHeight, s.QualityRuleMaxBitrateKbps, s.UploadBudgetCapKbps
	return c
}

func (b *Broker) playCapsLog() *slog.Logger {
	if b.deps.Logger != nil {
		return b.deps.Logger
	}
	return slog.Default()
}

// persistPlayCaps writes one device's declaration. It is best effort: a
// failed write only costs the first warm-up after a restart.
func (b *Broker) persistPlayCaps(ctx context.Context, key deviceKey, caps core.ClientCaps, at time.Time) {
	if b.deps.DB == nil {
		return
	}
	data, err := json.Marshal(packPlayCaps(caps))
	if err != nil || len(data) > maxStoredPlayCaps {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	_, err = b.deps.DB.ExecContext(ctx, `INSERT INTO sessions_play_caps(viewer_id,protocol,device_id,caps,updated_at) VALUES(?,?,?,?,?)
		ON CONFLICT(viewer_id,protocol,device_id) DO UPDATE SET caps=excluded.caps,updated_at=excluded.updated_at`,
		key.viewer, string(key.protocol), key.device, string(data), at.UnixMilli())
	if err != nil {
		b.playCapsLog().Warn("play caps not stored", "protocol", key.protocol, "err", err)
	}
}

// loadPlayCaps reads one device's stored declaration within playCapsTTL.
func (b *Broker) loadPlayCaps(ctx context.Context, key deviceKey) (core.ClientCaps, time.Time, bool) {
	if b.deps.DB == nil {
		return core.ClientCaps{}, time.Time{}, false
	}
	started := time.Now()
	var data string
	var updated int64
	err := b.deps.DB.QueryRowContext(ctx, `SELECT caps,updated_at FROM sessions_play_caps WHERE viewer_id=? AND protocol=? AND device_id=?`,
		key.viewer, string(key.protocol), key.device).Scan(&data, &updated)
	if errors.Is(err, sql.ErrNoRows) || err != nil {
		return core.ClientCaps{}, time.Time{}, false
	}
	at := time.UnixMilli(updated)
	age := b.deps.Now().Sub(at)
	if age > playCapsTTL || age < -time.Minute {
		return core.ClientCaps{}, time.Time{}, false
	}
	var stored storedPlayCaps
	if json.Unmarshal([]byte(data), &stored) != nil {
		return core.ClientCaps{}, time.Time{}, false
	}
	b.playCapsLog().Info("play caps loaded from database", "protocol", key.protocol, "age_ms", age.Milliseconds(),
		"duration_ms", time.Since(started).Milliseconds())
	return stored.unpack(), at, true
}

// startupVideoFailures returns the lowest observed failed height per codec
// on this device. Failed decoder observations live alongside the declaration
// so a client posting the same optimistic caps cannot overwrite them.
func (b *Broker) startupVideoFailures(ctx context.Context, key deviceKey) map[string]int {
	if b.deps.DB == nil {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.playCapsByDevice[key].failedVideo
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var data string
	if err := b.deps.DB.QueryRowContext(ctx, `SELECT failed_video FROM sessions_play_caps WHERE viewer_id=? AND protocol=? AND device_id=?`,
		key.viewer, string(key.protocol), key.device).Scan(&data); err != nil {
		return nil
	}
	var failed map[string]int
	if json.Unmarshal([]byte(data), &failed) != nil {
		return nil
	}
	return failed
}

func addStartupVideoFailure(failed map[string]int, codec string, height int) bool {
	previous := failed[codec]
	if previous > 0 {
		if previous <= height {
			return false
		}
	} else if len(failed) >= 16 {
		return false
	}
	failed[codec] = height
	return true
}

func (b *Broker) rememberStartupVideoFailure(ctx context.Context, s *brokerSession, codec string, height int) {
	if s.public.Device.ID == "" || len(s.public.Device.ID) > 1024 || len(codec) > 32 {
		return
	}
	key := deviceKey{viewer: s.public.ViewerID, protocol: s.public.Protocol, device: s.public.Device.ID}
	if b.deps.DB == nil {
		b.mu.Lock()
		defer b.mu.Unlock()
		entry, exists := b.playCapsByDevice[key]
		if !exists && len(b.playCapsByDevice) >= maxRememberedPlayCaps {
			return
		}
		entry.failedVideo = maps.Clone(entry.failedVideo)
		if entry.failedVideo == nil {
			entry.failedVideo = make(map[string]int)
		}
		if addStartupVideoFailure(entry.failedVideo, codec, height) {
			b.playCapsByDevice[key] = entry
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := b.persistStartupVideoFailure(ctx, key, s.caps, codec, height); err != nil {
		b.playCapsLog().Warn("playback decoder observation could not be stored", "protocol", key.protocol, "err", err)
	}
}

func (b *Broker) persistStartupVideoFailure(ctx context.Context, key deviceKey, caps core.ClientCaps, codec string, height int) error {
	data, err := json.Marshal(packPlayCaps(caps))
	if err != nil || len(data) > maxStoredPlayCaps {
		return err
	}
	_, err = b.deps.DB.ExecContext(ctx, `INSERT INTO sessions_play_caps(viewer_id,protocol,device_id,caps,updated_at)
		VALUES(?,?,?,?,?) ON CONFLICT(viewer_id,protocol,device_id) DO NOTHING`, key.viewer, string(key.protocol), key.device, string(data), b.deps.Now().UnixMilli())
	if err != nil {
		return err
	}
	// Compare and swap protects concurrent observations on different nodes.
	for {
		var previous string
		if err := b.deps.DB.QueryRowContext(ctx, `SELECT failed_video FROM sessions_play_caps WHERE viewer_id=? AND protocol=? AND device_id=?`,
			key.viewer, string(key.protocol), key.device).Scan(&previous); err != nil {
			return err
		}
		failed := make(map[string]int)
		if err := json.Unmarshal([]byte(previous), &failed); err != nil {
			return err
		}
		if !addStartupVideoFailure(failed, codec, height) {
			return nil
		}
		data, err := json.Marshal(failed)
		if err != nil {
			return err
		}
		at := b.deps.Now().UnixMilli()
		result, err := b.deps.DB.ExecContext(ctx, `UPDATE sessions_play_caps SET failed_video=?,
			updated_at=CASE WHEN updated_at<? THEN ? ELSE updated_at END
			WHERE viewer_id=? AND protocol=? AND device_id=? AND failed_video=?`, string(data), at, at, key.viewer, string(key.protocol), key.device, previous)
		if err != nil {
			return err
		}
		if rows, err := result.RowsAffected(); err != nil || rows > 0 {
			return err
		}
	}
}
