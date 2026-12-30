package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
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
	// failed_video and failure_caps held failed starts until v0.4.2. Nothing
	// reads or writes them: a failed start counts for that start alone.
	store.Register("sessions_play_caps", 2, `ALTER TABLE sessions_play_caps ADD COLUMN failed_video TEXT NOT NULL DEFAULT '{}';`)
	// Legacy observations have no failure timestamp; updated_at tracks the
	// declaration and may have been refreshed long after the failure.
	store.Register("sessions_play_caps", 3, `UPDATE sessions_play_caps SET failed_video='{}' WHERE failed_video<>'{}';`)
	store.Register("sessions_play_caps", 4, `ALTER TABLE sessions_play_caps ADD COLUMN failure_caps TEXT NOT NULL DEFAULT '';
	UPDATE sessions_play_caps SET failed_video='{}' WHERE failed_video<>'{}';`)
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
	BroadcastLastResort       bool                   `json:"broadcastLastResort,omitempty"`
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
		OwnerPlayback: c.OwnerPlayback, BroadcastBitrateKbps: c.BroadcastBitrateKbps, BroadcastLastResort: c.BroadcastLastResort, BroadcastExclude: c.BroadcastExclude, BroadcastReadyRelease: c.BroadcastReadyRelease,
		NativeBrowserLiveHLS: c.NativeBrowserLiveHLS, MaxHeightSource: c.MaxHeightSource, DeviceMaxHeight: c.DeviceMaxHeight, DeviceMaxHeightCaptured: c.DeviceMaxHeightCaptured,
		QualityRuleMaxHeight: c.QualityRuleMaxHeight, QualityRuleMaxBitrateKbps: c.QualityRuleMaxBitrateKbps, UploadBudgetCapKbps: c.UploadBudgetCapKbps}
}

func (s storedPlayCaps) unpack() core.ClientCaps {
	c := s.Caps
	c.StaticRead, c.DVProfilesForced, c.ForcedOverrideApplied = s.StaticRead, s.DVProfilesForced, s.ForcedOverrideApplied
	c.OwnerPlayback = s.OwnerPlayback
	c.BroadcastLastResort = s.BroadcastLastResort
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
	write := func(ctx context.Context) error {
		b.playCapsWriteMu.Lock()
		defer b.playCapsWriteMu.Unlock()
		b.mu.Lock()
		current, ok := b.playCapsByDevice[key]
		b.mu.Unlock()
		if ok {
			if !current.stored.Equal(at) {
				return nil // The queued declaration was superseded locally.
			}
			return b.writePlayCaps(ctx, key, current.caps, at)
		}
		return b.writePlayCaps(ctx, key, caps, at)
	}
	if b.deliveryWrites != nil {
		// Check and enqueue under the same lock so an older caller cannot
		// replace the newer declaration in the outbox.
		b.mu.Lock()
		current := b.playCapsByDevice[key]
		if current.stored.Equal(at) {
			b.deliveryWrites.Enqueue("play-caps/"+strconv.FormatInt(key.viewer, 10)+"/"+string(key.protocol)+"/"+key.device, write)
		}
		b.mu.Unlock()
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := write(ctx); err != nil {
		b.playCapsLog().Warn("play caps not stored", "protocol", key.protocol, "err", err)
	}
}

func (b *Broker) writePlayCaps(ctx context.Context, key deviceKey, caps core.ClientCaps, at time.Time) error {
	data, err := json.Marshal(packPlayCaps(caps))
	if err != nil || len(data) > maxStoredPlayCaps {
		return err
	}
	_, err = b.deps.DB.ExecContext(ctx, `INSERT INTO sessions_play_caps(viewer_id,protocol,device_id,caps,updated_at) VALUES(?,?,?,?,?)
		ON CONFLICT(viewer_id,protocol,device_id) DO UPDATE SET caps=excluded.caps,updated_at=excluded.updated_at
		WHERE sessions_play_caps.updated_at<=excluded.updated_at`,
		key.viewer, string(key.protocol), key.device, string(data), at.UnixMilli())
	return err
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
