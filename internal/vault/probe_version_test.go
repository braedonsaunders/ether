package vault

import (
	"encoding/json"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// Stored tracks follow the same rule as stored probes: only a Matroska file
// stored before version 15 has to be read again.
func TestStoredTracksOfAnotherContainerStayAfterAMatroskaChange(t *testing.T) {
	for container, kept := range map[string]bool{"mp4": true, "mkv": false} {
		raw, err := json.Marshal(vaultTracksRecord{FactsVersion: 14, Info: core.MediaInfo{
			Container: container, Streams: []core.StreamInfo{{Type: "video", Codec: "hevc"}},
		}})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := decodeVaultMedia(string(raw)); ok != kept {
			t.Errorf("%s: stored tracks kept = %v, want %v", container, ok, kept)
		}
	}
}
