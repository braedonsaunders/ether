package core

import (
	"slices"
	"testing"
)

// Silo names the DTS-HD codec "dts_hd". A client that declares it plays both
// DTS-HD and the DTS core, as with every other spelling of the codec.
func TestClientCapsKnowsUnderscoreDTSHD(t *testing.T) {
	caps := ClientCaps{AudioCodecs: []string{"aac", "dts_hd"}}
	for _, codec := range []string{"dtshd", "dts-hd", "dtshd_ma", "dca-ma", "dts_hd", "dts"} {
		if !caps.SupportsAudio(codec) {
			t.Errorf("%s should play on a client that declares dts_hd", codec)
		}
	}
	if (ClientCaps{AudioCodecs: []string{"dts"}}).SupportsAudio("dts_hd") {
		t.Error("a client limited to the DTS core must not claim DTS-HD")
	}
	caps.ConvertSurroundAudio = true
	if caps.SupportsAudio("dts_hd") {
		t.Error("the surround conversion rule must still cover dts_hd")
	}
	if got := FilterOutSurroundAudio([]string{"aac", "dts_hd"}); !slices.Equal(got, []string{"aac"}) {
		t.Errorf("surround formats left after filtering: %v", got)
	}
}
