package livetv

import (
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

// A live look at a channel can name no frame rate, and a Steady output then takes 30.
// The pieces a copy has handed out say what the picture really has.

// copiedRatePieces is how many of the newest copied pieces are counted.
const copiedRatePieces = 5

// copiedRate is the frame rate of the newest copied pieces, 0 where their pictures can't
// be counted.
func (t *ownedTimeline) copiedRate() float64 {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	var pieces [][]byte
	for _, list := range [][]*ownedSegment{t.pending, t.window} {
		for i := len(list) - 1; i >= 0 && len(pieces) < copiedRatePieces; i-- {
			if s := list[i]; !s.slate && s.ext == "ts" && len(s.data) > 0 {
				pieces = append(pieces, s.data)
			}
		}
	}
	t.mu.Unlock()
	return pictureRate(pieces)
}

// pictureRate counts the steps between the times of the pictures. It goes by the common
// step, so pictures that are missing and jumps in the time don't count.
func pictureRate(pieces [][]byte) float64 {
	var steps []int64
	for _, b := range pieces {
		var times []int64
		for at := 0; at+tsPacket <= len(b); at += tsPacket {
			pkt := b[at : at+tsPacket]
			if pkt[0] != 0x47 {
				return 0
			}
			pl := payloadAt(pkt)
			if !startsMedia(pkt, pl) || pkt[pl+3]&0xf0 != 0xe0 {
				continue
			}
			if pts, _ := pesTimes(pkt, pl); pts >= 0 {
				times = append(times, readPESTime(pkt[pts:]))
			}
		}
		slices.Sort(times)
		for i := 1; i < len(times); i++ {
			if d := times[i] - times[i-1]; d > 0 {
				steps = append(steps, d)
			}
		}
	}
	if len(steps) < 30 {
		return 0
	}
	sorted := slices.Sorted(slices.Values(steps))
	common := sorted[len(sorted)/2]
	var sum, n int64
	for _, d := range steps {
		if d*10 >= common*9 && d*10 <= common*11 {
			sum, n = sum+d, n+1
		}
	}
	// A time stamp is in ticks of a 90 kHz clock. Anything outside broadcast rates
	// is a stream that states its times some other way.
	rate := float64(n) * tsClockHz / float64(sum)
	if n*2 < int64(len(steps)) || rate < 20 || rate > 121 {
		return 0
	}
	return rate
}

// withRate is info with the given frame rate for its picture, leaving info as it is.
func withRate(info *core.MediaInfo, rate float64) *core.MediaInfo {
	out := core.MediaInfo{}
	if info != nil {
		out = *info
	}
	out.Streams = slices.Clone(out.Streams)
	for i := range out.Streams {
		if out.Streams[i].Type == "video" {
			out.Streams[i].FrameRate, out.Streams[i].AverageFrameRate = rate, nil
			return &out
		}
	}
	out.Streams = append(out.Streams, core.StreamInfo{Type: "video", FrameRate: rate})
	return &out
}

// declaredRate is the frame rate info names for its picture, 0 without one.
func declaredRate(info *core.MediaInfo) float64 {
	if info == nil {
		return 0
	}
	v := info.Video()
	switch {
	case v == nil:
		return 0
	case (v.FrameRate <= 0 || v.FrameRate > 120) && v.AverageFrameRate != nil && *v.AverageFrameRate > 0:
		return *v.AverageFrameRate
	case v.FrameRate > 120:
		return 0
	}
	return v.FrameRate
}
