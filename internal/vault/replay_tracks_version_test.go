package vault

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Version 14 stored tracks stay valid for every container except
// Matroska/WebM; Matroska, WebM, an unknown or empty container, older
// versions and newer versions are cache misses.
func TestVaultTracksVersion14ReusedOnlyOutsideMatroska(t *testing.T) {
	for _, tc := range []struct {
		version   int
		container string
		want      bool
	}{
		{14, "mp4", true},
		{14, "MPEGTS", true},
		{14, "mpegts", true},
		{14, "mkv", false},
		{14, "webm", false},
		{14, "", false},
		{14, "unknown", false},
		{13, "mp4", false},
		{core.ProbeFactsVersion, "mkv", true},
		{16, "mp4", false},
		{16, "mkv", false},
		{16, "", false},
	} {
		info := core.MediaInfo{
			Container: tc.container,
			Duration:  45 * time.Minute,
			Size:      1 << 30,
			Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080},
				{Index: 1, Type: "audio", Codec: "aac"},
			},
		}
		raw, err := json.Marshal(vaultTracksRecord{FactsVersion: tc.version, Info: info})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := decodeVaultMedia(string(raw)); ok != tc.want {
			t.Errorf("version %d container %q: reused=%v, want %v", tc.version, tc.container, ok, tc.want)
		}
	}
}

// Stored tracks from version 14 are read through the library for MP4 and
// TS, while a version 14 Matroska row and one with no container are misses.
func TestVaultTracksStoreReusesVersion14NonMatroska(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	v, err := Open(ctx, Options{Dir: t.TempDir(), DB: db})
	if err != nil {
		t.Fatal(err)
	}
	ts, ok := v.(TrackStore)
	if !ok {
		t.Fatal("vault does not implement TrackStore")
	}
	for _, tc := range []struct {
		key       Key
		facts     int
		container string
		want      bool
	}{
		{"k-mp4", 14, "mp4", true},
		{"k-ts", 14, "mpegts", true},
		{"k-mkv", 14, "mkv", false},
		{"k-webm", 14, "webm", false},
		{"k-empty", 14, "", false},
		{"k-old", 13, "mp4", false},
		{"k-newer", 16, "mp4", false},
	} {
		info := core.MediaInfo{
			Container: tc.container,
			Duration:  42 * time.Minute,
			Size:      2 << 30,
			Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080},
				{Index: 1, Type: "audio", Codec: "aac"},
			},
		}
		raw, err := json.Marshal(vaultTracksRecord{FactsVersion: tc.facts, Info: info})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO vault_tracks(key,season,episode,info_json,updated_at) VALUES(?,0,0,?,0)`, tc.key, string(raw)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		key  Key
		want bool
	}{
		{"k-mp4", true},
		{"k-ts", true},
		{"k-mkv", false},
		{"k-webm", false},
		{"k-empty", false},
		{"k-old", false},
		{"k-newer", false},
	} {
		got, hit, err := ts.Tracks(ctx, tc.key, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if hit != tc.want {
			t.Errorf("key %s: hit=%v, want %v", tc.key, hit, tc.want)
		}
		if hit && got.Duration != 42*time.Minute {
			t.Errorf("key %s: duration = %v, want 42m", tc.key, got.Duration)
		}
	}
}
