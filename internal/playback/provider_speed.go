package playback

import (
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/speedtest"
)

type throughputSample struct {
	key      core.RatingKey
	protocol string
	release  string
	speedtest.Observation
}

func (m *Manager) observeThroughput(key core.RatingKey, protocol, release string, at time.Time, readBps, mediaBps float64) {
	if protocol != core.ProtocolUsenet && protocol != core.ProtocolTorrent && protocol != core.ProtocolHTTP {
		return
	}
	m.throughputMu.Lock()
	defer m.throughputMu.Unlock()
	set := &m.throughputSamples
	for i, previous := range *set {
		if previous.key == key && previous.protocol == protocol && previous.release == release {
			if at.Before(previous.At) {
				return
			}
			*set = slices.Delete(*set, i, i+1)
			break
		}
	}
	const maxSamples = 32
	if len(*set) == maxSamples {
		*set = slices.Delete(*set, 0, 1)
	}
	*set = append(*set, throughputSample{
		key:      key,
		protocol: protocol,
		release:  release,
		Observation: speedtest.Observation{
			At:            at,
			SourceReadBps: int64(readBps),
			MediaBps:      int64(mediaBps),
		},
	})
}

// ProviderSpeedEvidence reuses the playback rate estimator's bounded window
// of recent titles. The median is a recent-playback baseline for the console.
func (m *Manager) ProviderSpeedEvidence() (typicalMbps float64, usenet []speedtest.Observation) {
	if m == nil {
		return 0, nil
	}
	m.throughputMu.Lock()
	defer m.throughputMu.Unlock()
	var rates []int64
	torrentTitles := make(map[core.RatingKey]bool)
	now := m.now()
	for _, sample := range slices.Backward(m.throughputSamples) {
		age := now.Sub(sample.At)
		switch sample.protocol {
		case core.ProtocolTorrent:
			if age <= 24*time.Hour && !torrentTitles[sample.key] {
				rates = append(rates, sample.MediaBps)
				torrentTitles[sample.key] = true
			}
		case core.ProtocolUsenet:
			if age <= 24*time.Hour {
				rates = append(rates, sample.MediaBps)
			}
			if age <= time.Hour {
				usenet = append(usenet, sample.Observation)
			}
		}
	}
	slices.Reverse(usenet)
	if len(rates) > 0 {
		slices.Sort(rates)
		n := len(rates)
		typicalMbps = (float64(rates[(n-1)/2]) + float64(rates[n/2])) * 4 / 1e6
	}
	return
}

// A fast burst clears the current delivery stall once. Another stall on
// this input lets the next burst report recovery again.
func (g *generation) observePlaybackSpeed(observer core.PlaybackSourceSpeedObserver, _ core.RatingKey, _ time.Time, slow bool) {
	if slow {
		g.reportedRecovery.Store(false)
		return
	}
	if !g.reportedRecovery.Swap(true) {
		observer.ObserveRecoveredPlaybackSource(g.res.Release)
	}
}
