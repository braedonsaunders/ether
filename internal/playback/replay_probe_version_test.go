package playback

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A persisted Matroska probe from before the track-end duration selection
// carries the header duration. After the selection changes, that older
// persisted fact must be a cache miss and get re-probed lazily.
func TestHeaderOnlyMatroskaProbeIsCacheMissAfterTrackEndVersion(t *testing.T) {
	info := core.MediaInfo{
		Container: "mkv",
		Size:      1993340497,
		Duration:  1465037 * time.Millisecond,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "hevc"},
			{Index: 1, Type: "audio", Codec: "aac", Language: "eng"},
		},
	}
	old, err := json.Marshal(probeFactsRecord{FactsVersion: 14, Info: info})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := decodePersistedProbe(string(old)); ok {
		t.Fatal("facts version 14 persisted probe with the header duration was reused")
	}
	current, err := json.Marshal(probeFactsRecord{FactsVersion: core.ProbeFactsVersion, Info: info})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := decodePersistedProbe(string(current)); !ok {
		t.Fatal("current persisted probe rejected")
	}
}

// Version 14 stays valid for every container except Matroska/WebM, so
// MP4 and TS probes are not thrown away by the version bump. Matroska,
// WebM, an empty or unknown container, an older version and a newer
// version are misses.
func TestPersistedProbeVersion14ReusedOnlyOutsideMatroska(t *testing.T) {
	for _, tc := range []struct {
		version   int
		container string
		want      bool
	}{
		{14, "mp4", true},
		{14, "MP4", true},
		{14, "mpegts", true},
		{14, " ts ", true},
		{14, "avi", true},
		{14, "mkv", false},
		{14, "MKV", false},
		{14, "matroska", false},
		{14, "webm", false},
		{14, "WebM", false},
		{14, "", false},
		{14, "unknown", false},
		{13, "mp4", false},
		{13, "mkv", false},
		{core.ProbeFactsVersion, "mp4", true},
		{core.ProbeFactsVersion, "mkv", true},
		{16, "mp4", false},
		{16, "mkv", false},
		{16, "", false},
	} {
		info := core.MediaInfo{
			Container: tc.container,
			Size:      123456,
			Duration:  44 * time.Minute,
			Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "h264"},
				{Index: 1, Type: "audio", Codec: "aac"},
			},
		}
		raw, err := json.Marshal(probeFactsRecord{FactsVersion: tc.version, Info: info})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := decodePersistedProbe(string(raw)); ok != tc.want {
			t.Errorf("version %d container %q: reused=%v, want %v", tc.version, tc.container, ok, tc.want)
		}
	}
}
