package sessions

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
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

// Only device declarations belong here. Per-play quality and network or
// owner limits can change between two requests from the same installation.
func startupCapsIdentity(c core.ClientCaps) string {
	height := c.MaxHeight
	if c.DeviceMaxHeightCaptured {
		height = c.DeviceMaxHeight
	}
	bitrate := c.MaxBitrateKbps
	if c.ExplicitMaxBitrate || c.DefaultRemoteBitrate || frontend.InfuseJellyfin(c.Product) {
		bitrate = 0
	}
	data, _ := json.Marshal(core.ClientCaps{
		Product: c.Product, Version: c.Version, Platform: c.Platform, PlatformVersion: c.PlatformVersion,
		MaxHeight: height, MaxBitrateKbps: bitrate,
		VideoCodecs: c.VideoCodecs, AudioCodecs: c.AudioCodecs, SubtitleCodecs: c.SubtitleCodecs,
		Containers: c.Containers, HLSContainers: c.HLSContainers,
		TranscodeVideoCodecs: c.TranscodeVideoCodecs, TranscodeAudioCodecs: c.TranscodeAudioCodecs,
		TranscodeAACMaxChannels: c.TranscodeAACMaxChannels, AudioLimits: c.AudioLimits,
		VideoProfiles: c.VideoProfiles, VideoLevels: c.VideoLevels, Profiles: c.Profiles,
		HDR10: c.HDR10, ExplicitNoHDR: c.ExplicitNoHDR, HDRFormats: c.HDRFormats,
		DolbyVision: c.DolbyVision, DolbyVisionBaseOnly: c.DolbyVisionBaseOnly,
		DVProfiles: c.DVProfiles, DVProfilesExplicit: c.DVProfilesExplicit, DVProfileVariants: c.DVProfileVariants,
		OriginalPlayback: c.OriginalPlayback,
	})
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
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
	identity := startupCapsIdentity(caps)
	write := func(ctx context.Context) error {
		_, err := b.deps.DB.ExecContext(ctx, `INSERT INTO sessions_play_caps(viewer_id,protocol,device_id,caps,updated_at,failure_caps) VALUES(?,?,?,?,?,?)
			ON CONFLICT(viewer_id,protocol,device_id) DO UPDATE SET caps=excluded.caps,updated_at=excluded.updated_at,
			failed_video=CASE WHEN sessions_play_caps.failure_caps=excluded.failure_caps THEN sessions_play_caps.failed_video ELSE '{}' END,
			failure_caps=excluded.failure_caps
			WHERE sessions_play_caps.updated_at<=excluded.updated_at`, key.viewer, string(key.protocol), key.device, string(data), at.UnixMilli(), identity)
		return err
	}
	if b.deliveryWrites != nil {
		b.deliveryWrites.Enqueue("play-caps/"+strconv.FormatInt(key.viewer, 10)+"/"+string(key.protocol)+"/"+key.device, write)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := write(ctx); err != nil {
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

type startupVideoFailure struct {
	Height int   `json:"height"`
	At     int64 `json:"at"`
}

func (f startupVideoFailure) current(now time.Time) bool {
	age := now.Sub(time.UnixMilli(f.At))
	return f.Height > 0 && age <= 24*time.Hour && age >= -time.Minute
}

func (b *Broker) startupVideoFailuresForVersion(ctx context.Context, key deviceKey, prefix, version string) map[string]int {
	b.mu.Lock()
	entry := b.playCapsByDevice[key]
	b.mu.Unlock()
	var observations map[string]startupVideoFailure
	if b.deps.DB == nil {
		observations = entry.failedVideo
	} else {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		var data, identity, declaration string
		if err := b.deps.DB.QueryRowContext(ctx, `SELECT failed_video,failure_caps,caps FROM sessions_play_caps WHERE viewer_id=? AND protocol=? AND device_id=?`,
			key.viewer, string(key.protocol), key.device).Scan(&data, &identity, &declaration); err != nil {
			return nil
		}
		if entry.failureIdentity != "" && entry.failureIdentity != identity {
			return nil // A changed declaration is still being persisted.
		}
		if entry.failureIdentity == "" {
			var stored storedPlayCaps
			if json.Unmarshal([]byte(declaration), &stored) != nil {
				return nil
			}
			entry.caps = stored.Caps
		}
		if json.Unmarshal([]byte(data), &observations) != nil {
			return nil
		}
	}
	if version != "" && entry.caps.Version != version {
		return nil
	}
	now := b.deps.Now()
	failed := make(map[string]int, len(observations))
	for name, observation := range observations {
		codec, matches := strings.CutPrefix(name, prefix)
		if matches && !strings.Contains(codec, "/") && observation.current(now) {
			failed[codec] = observation.Height
		}
	}
	return failed
}

func (b *Broker) rememberStartupVideoFailure(ctx context.Context, s *brokerSession, prefix, codec string, height int) {
	if len(codec) > 32 {
		return
	}
	name := prefix + codec
	now := b.deps.Now()
	b.updateStartupVideoFailures(ctx, s, true, func(failed map[string]startupVideoFailure) bool {
		maps.DeleteFunc(failed, func(_ string, f startupVideoFailure) bool { return !f.current(now) })
		if previous := failed[name]; previous.Height > 0 && previous.Height <= height {
			return false // Keep the original expiry when this adds no new evidence.
		}
		if failed[name].Height == 0 && len(failed) >= 16 {
			if prefix == "" {
				return false
			}
			// Replace the oldest observation so fresh retry evidence is
			// accepted even after several other titles failed.
			var oldest string
			for key, observation := range failed {
				if oldest == "" || observation.At < failed[oldest].At {
					oldest = key
				}
			}
			delete(failed, oldest)
		}
		failed[name] = startupVideoFailure{Height: height, At: now.UnixMilli()}
		return true
	})
}

func (b *Broker) clearStartupVideoFailure(ctx context.Context, s *brokerSession, codec string, height int, pictured time.Time) {
	b.updateStartupVideoFailures(ctx, s, false, func(failed map[string]startupVideoFailure) bool {
		f := failed[codec]
		if f.Height == 0 || height < f.Height || pictured.UnixMilli() <= f.At {
			return false
		}
		delete(failed, codec)
		return true
	})
}

func (b *Broker) updateStartupVideoFailures(ctx context.Context, s *brokerSession, create bool, update func(map[string]startupVideoFailure) bool) {
	if s.public.Device.ID == "" || len(s.public.Device.ID) > 1024 {
		return
	}
	key := deviceKey{viewer: s.public.ViewerID, protocol: s.public.Protocol, device: s.public.Device.ID}
	b.mu.Lock()
	entry, exists := b.playCapsByDevice[key]
	if entry.failureIdentity != "" && ((s.caps.Version != "" && entry.caps.Version != s.caps.Version) ||
		(!entry.changed.IsZero() && !s.public.StartedAt.IsZero() && s.public.StartedAt.Before(entry.changed))) {
		b.mu.Unlock()
		return
	}
	if b.deps.DB == nil {
		defer b.mu.Unlock()
		if entry.failureIdentity == "" {
			entry.caps.Version = s.caps.Version
		}
		if b.playCapsByDevice == nil {
			b.playCapsByDevice = make(map[deviceKey]rememberedPlayCaps)
		}
		if !exists && (!create || len(b.playCapsByDevice) >= maxRememberedPlayCaps) {
			return
		}
		entry.failedVideo = maps.Clone(entry.failedVideo)
		if entry.failedVideo == nil {
			entry.failedVideo = make(map[string]startupVideoFailure)
		}
		if update(entry.failedVideo) {
			if entry.at.IsZero() {
				entry.at = b.deps.Now()
			}
			b.playCapsByDevice[key] = entry
		}
		return
	}
	b.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	caps := s.caps
	if entry.failureIdentity != "" {
		caps = entry.caps
	}
	if err := b.persistStartupVideoFailures(ctx, key, caps, entry.failureIdentity, create, update); err != nil {
		b.playCapsLog().Warn("playback decoder observation could not be updated", "protocol", key.protocol, "err", err)
	}
}

func (b *Broker) persistStartupVideoFailures(ctx context.Context, key deviceKey, caps core.ClientCaps, identity string, create bool, update func(map[string]startupVideoFailure) bool) error {
	if create {
		data, err := json.Marshal(packPlayCaps(caps))
		if err != nil || len(data) > maxStoredPlayCaps {
			return err
		}
		_, err = b.deps.DB.ExecContext(ctx, `INSERT INTO sessions_play_caps(viewer_id,protocol,device_id,caps,updated_at,failure_caps)
			VALUES(?,?,?,?,?,?) ON CONFLICT(viewer_id,protocol,device_id) DO NOTHING`, key.viewer, string(key.protocol), key.device, string(data), b.deps.Now().UnixMilli(), startupCapsIdentity(caps))
		if err != nil {
			return err
		}
	}
	// Compare and swap protects concurrent observations on different nodes.
	for {
		var previous, currentIdentity, declaration string
		err := b.deps.DB.QueryRowContext(ctx, `SELECT failed_video,failure_caps,caps FROM sessions_play_caps WHERE viewer_id=? AND protocol=? AND device_id=?`,
			key.viewer, string(key.protocol), key.device).Scan(&previous, &currentIdentity, &declaration)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if identity != "" && identity != currentIdentity {
			return nil
		}
		var stored storedPlayCaps
		if caps.Version != "" && (json.Unmarshal([]byte(declaration), &stored) != nil || stored.Caps.Version != caps.Version) {
			return nil
		}
		failed := make(map[string]startupVideoFailure)
		if err := json.Unmarshal([]byte(previous), &failed); err != nil {
			return err
		}
		if !update(failed) {
			return nil
		}
		data, err := json.Marshal(failed)
		if err != nil {
			return err
		}
		// Failure observations keep their row alive even when the client did
		// not recently send another declaration.
		at := b.deps.Now().UnixMilli()
		result, err := b.deps.DB.ExecContext(ctx, `UPDATE sessions_play_caps SET failed_video=?,
			updated_at=CASE WHEN ?=1 AND updated_at<? THEN ? ELSE updated_at END
			WHERE viewer_id=? AND protocol=? AND device_id=? AND failed_video=? AND failure_caps=?`,
			string(data), create, at, at, key.viewer, string(key.protocol), key.device, previous, currentIdentity)
		if err != nil {
			return err
		}
		if rows, err := result.RowsAffected(); err != nil || rows > 0 {
			return err
		}
	}
}
