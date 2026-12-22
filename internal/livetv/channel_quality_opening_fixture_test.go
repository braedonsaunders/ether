package livetv

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type pendingChannelIndex struct {
	*stagedIndex
	ready <-chan struct{}
}

func (i pendingChannelIndex) Latest() (transcode.Segment, bool) {
	select {
	case <-i.ready:
		return i.stagedIndex.Latest()
	default:
		return transcode.Segment{}, false
	}
}

func (i pendingChannelIndex) Wait(ctx context.Context, after int64) (transcode.Segment, error) {
	select {
	case <-i.ready:
		for _, seg := range i.Since(after, 1) {
			return seg, nil
		}
		return transcode.Segment{}, core.ErrNotAvailable
	case <-ctx.Done():
		return transcode.Segment{}, ctx.Err()
	}
}

// When another viewer has started a rendition but it has not published its
// first media, a coalesced viewer must survive the same opening window.
func TestChannelQualityCoalescedTuneWaitsForPendingMedia(t *testing.T) {
	if os.Getenv("ETHER_CHANNEL_WARM_JOIN_GATE") != "1" {
		t.Skip("set ETHER_CHANNEL_WARM_JOIN_GATE=1 to check the concurrent opening deadline")
	}
	h := newStagedChannel(t)
	index := &stagedIndex{name: "720p-2000"}
	index.run(h.tag, 0, h.now, 2, 720)
	ready := make(chan struct{})
	stage := pendingChannelIndex{stagedIndex: index, ready: ready}
	r := h.rendition("720p-2000", 720, stage)
	ctx, cancel := context.WithTimeout(core.WithLiveApp(t.Context(), "vela"), 6*time.Second)
	defer cancel()
	started := time.Now()
	timer := time.AfterFunc(2750*time.Millisecond, func() { close(ready) })
	defer timer.Stop()
	result := make(chan error, 2)
	for _, cap := range []int{2500, 2000} {
		caps := fmp4Caps
		caps.MaxBitrateKbps = cap
		ss := h.viewer("joined", r, caps)
		ss.broadcast.joined = true
		ss.broadcast.reusedRendition = cap == 2000
		go func() { result <- h.s.awaitBroadcastStart(ctx, ss, ss.broadcast, h.c, caps) }()
	}
	for range 2 {
		if err := <-result; err != nil {
			t.Errorf("coalesced viewer failed before its rendition published opening media after %s: %v", time.Since(started).Round(time.Millisecond), err)
		}
	}
}
