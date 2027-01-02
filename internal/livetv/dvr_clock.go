package livetv

import (
	"maps"
	"os"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

type dvrTSClockRange struct {
	firstPTS, endPTS  int64
	firstDTS, lastDTS int64
	firstPCR, lastPCR int64
	hasPCR            bool
	video             bool
}

func tsClockDistance(after, before int64) int64 {
	return (after-before+tsClockWrap/2)&(tsClockWrap-1) - tsClockWrap/2
}

func dvrPESTiming(data []byte, kind string, duration time.Duration) (dvrTSClockRange, bool) {
	timing := dvrTSClockRange{video: kind == "video"}
	var ptsValues []int64
	var base int64
	visitTSMediaTimes(data, kind, func(pts, dts int64) {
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
	timing.firstPTS, timing.endPTS = first, last+frame
	return timing, true
}

func dvrTSTiming(data []byte, duration time.Duration) (dvrTSClockRange, bool) {
	timing, hasPES := dvrPESTiming(data, "video", duration)
	if !hasPES {
		timing, hasPES = dvrPESTiming(data, "audio", duration)
	}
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
	return timing, hasPES
}

func (timing dvrTSClockRange) shiftAfter(previous *dvr.CaptureTSClock, data []byte) int64 {
	delta := tsClockDistance(previous.EndPTS, timing.firstPTS)
	// One shift for all streams. If the new encoder reorders more
	// pictures or leads them by a different PCR interval, leave
	// enough room for those clocks to advance at the join too.
	adjust := max(0, tsClockDistance(previous.LastDTS, timing.firstDTS+delta)+1)
	if previous.HasPCR && timing.hasPCR {
		adjust = max(adjust, tsClockDistance(previous.LastPCR, timing.firstPCR+delta)+1)
	}
	// The last audio PES can hold several frames. The next encoder's
	// priming audio may start before the final one has played.
	if previous.AudioEndPTS != nil && timing.video {
		if audio, ok := dvrPESTiming(data, "audio", 0); ok {
			adjust = max(adjust, tsClockDistance(*previous.AudioEndPTS, audio.firstPTS+delta))
		}
	}
	return delta + adjust
}

func dvrTransportPiece(data []byte, duration time.Duration, previous *dvr.CaptureTSClock, newSpan bool) ([]byte, *dvr.CaptureTSClock) {
	if !isTS(data) || len(data)%tsPacket != 0 {
		// Leave fragmented MP4 intact. Keep an existing TS anchor if a torn
		// beginning of a span could not even be identified as transport stream.
		if previous != nil && newSpan {
			pending := *previous
			pending.PendingShift = true
			return data, &pending
		}
		return data, previous
	}
	timing, hasPES := dvrTSTiming(data, duration)
	if !hasPES && previous == nil {
		return data, nil
	}
	next := &dvr.CaptureTSClock{Counters: map[uint16]byte{}, Video: timing.video}
	if previous != nil {
		*next = *previous
		next.Counters = make(map[uint16]byte, len(previous.Counters))
		maps.Copy(next.Counters, previous.Counters)
		next.Video = previous.Video || timing.video
		if newSpan || previous.PendingShift {
			next.PendingShift = !hasPES || (previous.Video && !timing.video)
			next.Rewrite = true
			if hasPES {
				next.Delta = timing.shiftAfter(previous, data)
			} else if previous.HasPCR && timing.hasPCR {
				next.Delta = tsClockDistance(previous.LastPCR+1, timing.firstPCR)
			}
		}
	}
	if hasPES {
		next.EndPTS = (timing.endPTS + next.Delta) & (tsClockWrap - 1)
		next.LastDTS = (timing.lastDTS + next.Delta) & (tsClockWrap - 1)
	} else {
		next.EndPTS = (previous.EndPTS + duration.Microseconds()*90/1000) & (tsClockWrap - 1)
	}
	if timing.hasPCR {
		next.LastPCR = (timing.lastPCR + next.Delta) & (tsClockWrap - 1)
		next.HasPCR = true
	}
	if incoming := dvrTransportProgram(data); incoming != nil || newSpan {
		next.Source = incoming
	}
	next.AudioEndPTS = nil
	if timing.video && next.Source != nil {
		var sound holdSound
		for _, track := range next.Source.Tracks {
			switch track.Codec {
			case "aac", "ac3", "eac3":
				if sound.pid == 0 || track.PID < sound.pid {
					sound.pid, sound.codec = track.PID, track.Codec
				}
			}
		}
		if sound.pid != 0 {
			if end, ok := sound.endPTS(data); ok {
				end = (end + next.Delta) & (tsClockWrap - 1)
				next.AudioEndPTS = &end
			}
		}
	}
	if !next.Rewrite || next.Program == nil {
		next.Program = next.Source
	}
	if next.Rewrite {
		if remapped := dvrKeepTrackIDs(data, next.Source, next.Program); remapped != nil {
			shiftTSPackets(remapped, next.Delta, next.Counters)
			return remapped, next
		}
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
