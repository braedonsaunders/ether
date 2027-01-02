package transcode

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func legacyCapabilityKey(t *testing.T, cache *decodeProbeCache, key decodeKey, host, version, boot string) string {
	t.Helper()
	raw, err := json.Marshal([]any{4, cache.node, host, version, cache.deviceIdentity + ":" + boot,
		key.operation, key.variant, key.accel, key.device, key.codec, key.profile, key.pixel, key.depth})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// versionFourKey is a key as a check of version 4 stored it, which is what the rekeying
// makes of an older row. Later checks don't read it.
func versionFourKey(key string) string {
	return strings.Replace(key, fmt.Sprintf(`["hardware",%d,`, decodeProbeVersion), `["hardware",4,`, 1)
}

func TestCapabilityKeySurvivesHostReleaseAndBootChange(t *testing.T) {
	cache := decodeProbeCache{node: "encoder-a", deviceIdentity: "0x8086:0x4680:i915:abc:Intel iHD 25.1"}
	key := sourceDecodeKey(core.HWAccel{Name: AccelVAAPI, Device: DefaultVAAPIDevice}, &main10DecodeSample)
	want := versionFourKey(cache.storeKey(key))
	for i, boot := range []string{"428a1c54-8189-43cb-aff3-84d05829072f", "d15ada19-2231-494f-9db3-0c47e73a1f04", ""} {
		old := legacyCapabilityKey(t, &cache, key, fmt.Sprint(i), fmt.Sprintf("0.4.%d", i), boot)
		if got, ok := stableLegacyCapabilityKey(old); !ok || got != want {
			t.Fatalf("legacy key %s became %s, want %s", old, got, want)
		}
	}
	cache.deviceIdentity = "0x8086:0x4680:i915:abc:Intel iHD 25.2"
	if versionFourKey(cache.storeKey(key)) == want {
		t.Fatal("changed driver reused the old key")
	}
}

func TestCapabilityUpgradeAdoptsNewestDecodeRows(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, "DELETE FROM schema_migrations WHERE (component='transcode' AND version=6) OR component='"+capabilityKeysBackfill+"'"); err != nil {
		t.Fatal(err)
	}
	hw := core.HWAccel{Name: AccelVAAPI, Device: DefaultVAAPIDevice}
	cache := decodeProbeCache{ctx: ctx, db: db, build: "ffmpeg-a", node: "encoder-a",
		deviceIdentity: "0x8086:0x4680:i915:abc:Intel iHD 25.1"}
	sourceKey := sourceDecodeKey(hw, &main10DecodeSample)
	boot := "428a1c54-8189-43cb-aff3-84d05829072f"
	// More than one migration batch. Release order deliberately disagrees
	// with insertion order, as can happen when switching between local builds.
	for i := range 130 {
		host := fmt.Sprintf("container-%d", i)
		release := fmt.Sprintf("0.4.1-beta.%d", 130-i)
		decodeScope := legacyCapabilityKey(t, &cache, sourceKey, host, release, boot)
		if _, err := db.ExecContext(ctx, `INSERT INTO transcode_decode_caps(build, source, supported, reason)
			VALUES (?, ?, 1, ?)`, cache.build, decodeScope, host); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	var reason string
	if err := db.QueryRowContext(ctx, "SELECT reason FROM transcode_decode_caps WHERE build=? AND source=?",
		cache.build, versionFourKey(cache.storeKey(sourceKey))).Scan(&reason); err != nil || reason != "container-129" {
		t.Fatalf("latest decode result missing: %q %v", reason, err)
	}
	if _, _, _, ok := cache.loadResult(sourceKey); ok {
		t.Fatal("a result of an earlier check is still believed")
	}
	var rows int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM transcode_decode_caps").Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("duplicates remain, rows=%d err=%v", rows, err)
	}
}

func TestCapabilityUpgradeEndsWhereAnEarlierVersionStopped(t *testing.T) {
	db := store.OpenTest(t)
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	step := capabilityKeysChunk("-rowid", "CAST(rowid AS TEXT)", "rowid=CAST(? AS BIGINT)", false)
	if _, done, err := step(t.Context(), tx, `{"t":1,"r":5,"l":"7","k":0}`); err != nil || !done {
		t.Fatalf("done %t, %v", done, err)
	}
}
