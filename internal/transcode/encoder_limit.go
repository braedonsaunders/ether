package transcode

import (
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/hoststat"
)

const (
	leastAutomaticEncodes = 2
	mostAutomaticEncodes  = 16
	coresPerEncode        = 4 // one 1080p conversion on the processor
)

// encoderLimitLocked is how many videos may be converted at once: the owner's
// number, or 0 for no limit. Automatic sets no limit for a graphics card, whose
// driver refuses what it can't do, and one by its cores for a processor.
func (m *Manager) encoderLimitLocked() int {
	return m.encoderLimitStatusLocked().Effective
}

// automaticEncoderLimit is the plain limit by processor cores, or 0 with a card.
func automaticEncoderLimit(card bool, cores float64) int {
	if card {
		return 0
	}
	return min(max(int(cores/coresPerEncode), leastAutomaticEncodes), mostAutomaticEncodes)
}

// EncoderLimitStatus reports the enforced limit and whether an automatic
// choice was based on a usable hardware measurement.
type EncoderLimitStatus struct {
	Effective int
	Automatic bool
	Measured  bool
}

func (m *Manager) EncoderLimitStatus() EncoderLimitStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.encoderLimitStatusLocked()
}

func (m *Manager) encoderLimitStatusLocked() EncoderLimitStatus {
	if n := m.cfg.MaxTranscodes; n != config.AutomaticTranscodes {
		return EncoderLimitStatus{Effective: max(0, n)}
	}
	hw := m.currentHardware().hw
	card := hw.Name != "" && hw.Name != AccelNone && len(hw.Encoders) > 0
	return EncoderLimitStatus{Effective: automaticEncoderLimit(card, hoststat.CPUAllowance().Cores), Automatic: true, Measured: true}
}
