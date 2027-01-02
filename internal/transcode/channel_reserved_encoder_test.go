package transcode

import (
	"errors"
	"testing"
)

// An encoder reserved before its input is opened counts like one that runs, serves
// the output it was reserved for, and is free again after Release.
func TestAReservedChannelEncoderIsUsedAndGivenBack(t *testing.T) {
	m, _, _ := ledgerManager(32)
	m.cfg.MaxTranscodes = 1
	work := ChannelWork{Codec: "h264", Height: 720, FPSNum: 25, FPSDen: 1}
	for range 3 {
		g, err := m.ReserveChannelEncoder(t.Context(), work, "")
		if err != nil {
			t.Fatal(err)
		}
		if other, err := m.ReserveChannelEncoder(t.Context(), work, ""); !errors.Is(err, ErrTooManyTranscodes) || other != nil {
			t.Fatalf("a second one got %v, %v", other, err)
		}
		if _, slot, _, err := m.acquireChannelSlot(t.Context(), EncoderRequest{Grant: g}); err != nil || slot != g.slot {
			t.Fatalf("its own output got %v", err)
		}
		if n := m.EncodingCount(); n != 1 {
			t.Fatalf("%d encoders in use", n)
		}
		g.Release()
		g.Release()
		if n := m.EncodingCount(); n != 0 || len(m.channels.grants) != 0 {
			t.Fatalf("%d encoders and %d reservations left", n, len(m.channels.grants))
		}
	}
}
