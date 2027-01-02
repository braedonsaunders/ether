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

// Version 15 changed only what a Matroska probe reads: what was stored for any
// other file is still right and isn't read from the source again.
func TestOlderProbeOfAnotherContainerStaysStored(t *testing.T) {
	info := core.MediaInfo{
		Container: "mp4",
		Size:      1993340497,
		Duration:  1465037 * time.Millisecond,
		Streams:   []core.StreamInfo{{Index: 0, Type: "video", Codec: "hevc"}},
	}
	old, err := json.Marshal(probeFactsRecord{FactsVersion: 14, Info: info})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := decodePersistedProbe(string(old)); !ok {
		t.Fatal("facts version 14 probe of an MP4 was thrown away")
	}
}
