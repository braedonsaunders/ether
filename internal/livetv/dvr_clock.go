package livetv

import (
	"maps"
	"os"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

type dvrTSClockRange struct {
	firstPTS, pictureEnd int64
	firstDTS, lastDTS    int64
	firstPCR, lastPCR    int64
	hasPCR               bool
}

func tsClockDistance(after, before int64) int64 {
	return (after-before+tsClockWrap/2)&(tsClockWrap-1) - tsClockWrap/2
}

func dvrTSTiming(data []byte, duration time.Duration) (dvrTSClockRange, bool) {
	var timing dvrTSClockRange
	var ptsValues []int64
	var base int64
	visitTSVideoTimes(data, func(pts, dts int64) {
		if len(ptsValues) == 0 {
			base, timing.firstDTS = pts, dts
		}
		ptsValues = append(ptsValues, base+tsClockDistance(pts, base))
		timing.lastDTS = dts
	})
	if len(ptsValues) == 0 {
		return timing, false
	}
	slices.Sort(ptsValues)
	first, last := ptsValues[0], ptsValues[len(ptsValues)-1]
	if last-first > 600*90000 {
		return timing, false
	}
	var frame int64
	for i := 1; i < len(ptsValues); i++ {
		if step := ptsValues[i] - ptsValues[i-1]; step > 0 && (frame == 0 || step < frame) {
			frame = step
		}
	}
	if frame == 0 {
		frame = max(1, duration.Microseconds()*90/1000)
	}
	timing.firstPTS, timing.pictureEnd = first, last+frame
	var pcrPID uint16
	for off := 0; off+tsPacket <= len(data); off += tsPacket {
		p := data[off : off+tsPacket]
		if p[0] != 0x47 {
			continue
		}
		clock, ok := readTSPCR(p)
		pid := uint16(p[1]&0x1f)<<8 | uint16(p[2])
		if !ok || (timing.hasPCR && pid != pcrPID) {
			continue
		}
		if !timing.hasPCR {
			timing.firstPCR, timing.hasPCR, pcrPID = clock, true, pid
		}
		timing.lastPCR = clock
	}
	return timing, true
}

func dvrTransportPiece(data []byte, duration time.Duration, previous *dvr.CaptureTSClock, newSpan bool) ([]byte, *dvr.CaptureTSClock) {
	if !isTS(data) || len(data)%tsPacket != 0 {
		// An init and fragmented MP4 are written as before. Their track clocks
		// are not MPEG-TS timestamps.
		return data, nil
	}
	timing, ok := dvrTSTiming(data, duration)
	if !ok && (previous == nil || newSpan) {
		return data, nil
	}
	next := &dvr.CaptureTSClock{Counters: map[uint16]byte{}}
	if previous != nil {
		maps.Copy(next.Counters, previous.Counters)
		next.Delta, next.Rewrite = previous.Delta, previous.Rewrite
		if newSpan {
			next.Delta = tsClockDistance(previous.PictureEnd, timing.firstPTS)
			// One shift for all streams. If the new encoder reorders more
			// pictures or leads them by a different PCR interval, leave
			// enough room for those clocks to advance at the join too.
			adjust := max(0, tsClockDistance(previous.LastDTS, timing.firstDTS+next.Delta)+1)
			if previous.HasPCR && timing.hasPCR {
				adjust = max(adjust, tsClockDistance(previous.LastPCR, timing.firstPCR+next.Delta)+1)
			}
			next.Delta += adjust
			next.Rewrite = true
		}
	}
	if ok {
		next.PictureEnd = (timing.pictureEnd + next.Delta) & (tsClockWrap - 1)
		next.LastDTS = (timing.lastDTS + next.Delta) & (tsClockWrap - 1)
		next.LastPCR = (timing.lastPCR + next.Delta) & (tsClockWrap - 1)
		next.HasPCR = timing.hasPCR
	} else {
		next.PictureEnd, next.LastDTS, next.LastPCR, next.HasPCR = previous.PictureEnd, previous.LastDTS, previous.LastPCR, previous.HasPCR
	}
	if next.Rewrite {
		return shiftTS(data, next.Delta, next.Counters), next
	}
	// Save counters for a later splice without changing any bytes now.
	for off := 0; off+tsPacket <= len(data); off += tsPacket {
		p := data[off : off+tsPacket]
		pid := uint16(p[1]&0x1f)<<8 | uint16(p[2])
		if p[0] == 0x47 && p[3]&0x10 != 0 && pid != 0x1fff {
			next.Counters[pid] = p[3] & 0xf
		}
	}
	return data, next
}

func readDVRTransportTail(f *os.File, size int64) *dvr.CaptureTSClock {
	const packets = 8192
	if size%tsPacket != 0 {
		return nil
	}
	length := min(size, packets*tsPacket)
	data := make([]byte, length)
	if _, err := f.ReadAt(data, size-length); err != nil {
		return nil
	}
	_, clock := dvrTransportPiece(data, 0, nil, false)
	return clock
}
