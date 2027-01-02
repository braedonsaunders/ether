package transcode

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestAutomaticEncoderLimit(t *testing.T) {
	for cores, want := range map[float64]int{0: 2, 1: 2, 4: 2, 12: 3, 16: 4, 32: 8, 128: 16} {
		if got := automaticEncoderLimit(false, cores); got != want {
			t.Errorf("a processor of %v cores converts %d at once, want %d", cores, got, want)
		}
		if got := automaticEncoderLimit(true, cores); got != 0 {
			t.Errorf("a card beside %v cores has a limit of %d, want none", cores, got)
		}
	}
	m, _, _ := ledgerManager(8)
	for chosen, want := range map[int]int{0: 0, 1: 1, 2: 2, 12: 12} {
		m.cfg.MaxTranscodes = chosen
		if got := m.VideoEncoderLimit(); got != want {
			t.Errorf("owner chose %d: limit %d", chosen, got)
		}
		if got := m.EncoderLimitStatus(); got != (EncoderLimitStatus{Effective: want}) {
			t.Errorf("owner chose %d: status %+v", chosen, got)
		}
	}
	m.cfg.MaxTranscodes = config.AutomaticTranscodes
	if got := m.EncoderLimitStatus(); !got.Automatic || !got.Measured || got.Effective < 2 {
		t.Errorf("without a card: %+v", got)
	}
	m.editTestState(func(st *hardwareState) {
		st.hw = core.HWAccel{Name: AccelQSV, Encoders: []string{"h264_qsv"}}
	})
	if got := m.EncoderLimitStatus(); got != (EncoderLimitStatus{Automatic: true, Measured: true}) {
		t.Errorf("with a card: %+v", got)
	}
}
