package livetv

import (
	"cmp"
	"errors"
	"io"
	"math"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

const (
	dvrClockProbeSize = 4096 * tsPacket
	dvrClockProbes    = 24
	dvrClockReadLimit = 64
)

// ErrUnclearDVRClock means the available samples could not account for the
// recording's saved media duration. The original timestamps should be served.
var ErrUnclearDVRClock = errors.New("could not verify the recording's clock")

type dvrClockPoint struct {
	at, pat, dts, frame int64
	key                 bool
}

type dvrClockInterval struct {
	first, last dvrClockPoint
	surprise    float64
}

type dvrClockScan struct {
	file      io.ReaderAt
	size      int64
	ticks     int64
	reads     int
	elapsed   int64
	spans     []dvr.RecordingSpan
	intervals []dvrClockInterval
}

// FindDVRClockSpans measures the timestamp length against the duration of
// written media. It narrows suspect intervals until any missing or extra time
// is accounted for by confirmed joins, within a fixed I/O budget.
func FindDVRClockSpans(file io.ReaderAt, size int64, duration time.Duration, gaps int) ([]dvr.RecordingSpan, error) {
	if size < 5*tsPacket || size%tsPacket != 0 || duration <= 0 {
		return nil, ErrUnclearDVRClock
	}
	s := dvrClockScan{file: file, size: size, ticks: duration.Microseconds() * 90 / 1000}
	count := min(dvrClockProbes, int(1+(size-1)/dvrClockProbeSize))
	var previous dvrClockPoint
	havePoint := false
	for i := range count {
		off := max(0, size-dvrClockProbeSize) * int64(i) / int64(max(1, count-1))
		off -= off % tsPacket
		points, err := s.sample(off)
		if err != nil {
			return nil, err
		}
		for _, point := range points {
			if !havePoint {
				previous, havePoint = point, true
				continue
			}
			if point.at <= previous.at {
				continue
			}
			if err := s.measure(previous, point, previous.at >= off); err != nil {
				return nil, err
			}
			previous = point
		}
	}
	if !havePoint || previous.frame == 0 {
		return nil, ErrUnclearDVRClock
	}
	s.elapsed += previous.frame
	// The sum of playlist segment lengths has some rounding and may end
	// slightly before or after the last picture. That allowance is in seconds,
	// regardless of the length of the file.
	const slop = 3 * 90000
	for s.elapsed < s.ticks-slop || s.elapsed > s.ticks+slop {
		if len(s.intervals) == 0 {
			return nil, ErrUnclearDVRClock
		}
		if err := s.refine(); err != nil {
			return nil, err
		}
	}
	// The recorder can count an interruption even when its source's clock
	// carries on. The number of interruptions alone never establishes a join.
	if len(s.spans) > gaps {
		return nil, ErrUnclearDVRClock
	}
	if len(s.spans) == 0 && gaps > 1 && len(s.intervals) > 0 {
		// Opposite jumps can hide in the unsampled intervals and leave the
		// total unchanged. A matching total cannot establish a clean clock.
		return nil, ErrUnclearDVRClock
	}
	slices.SortFunc(s.spans, func(a, b dvr.RecordingSpan) int { return cmp.Compare(a.Offset, b.Offset) })
	var offset int64
	for i := range s.spans {
		offset += s.spans[i].Delta
		s.spans[i].Delta = offset
	}
	return s.spans, nil
}

func (s *dvrClockScan) measure(a, b dvrClockPoint, adjacent bool) error {
	gap := tsClockDistance(b.dts, a.dts)
	if !adjacent {
		// Byte rate only orders the search. It is never evidence of a join.
		expected := float64(b.at-a.at) * float64(s.ticks) / float64(s.size)
		s.intervals = append(s.intervals, dvrClockInterval{a, b, math.Abs(float64(gap) - expected)})
	} else if (gap < -45000 || gap > max(45000, 3*a.frame)) && b.pat > a.at && b.key && a.frame != 0 {
		// A PAT followed by a key picture confirms the new clock. Across a
		// damaged stretch without this evidence, keep the measured distance.
		if len(s.spans) == dvrClockReadLimit {
			return ErrUnclearDVRClock
		}
		s.spans = append(s.spans, dvr.RecordingSpan{Offset: b.pat, Delta: tsClockDistance(a.dts+a.frame, b.dts)})
		gap = a.frame
	}
	s.elapsed += gap
	return nil
}

func (s *dvrClockScan) refine() error {
	best := 0
	for i := 1; i < len(s.intervals); i++ {
		if s.intervals[i].surprise > s.intervals[best].surprise {
			best = i
		}
	}
	a, b := s.intervals[best].first, s.intervals[best].last
	s.intervals[best] = s.intervals[len(s.intervals)-1]
	s.intervals = s.intervals[:len(s.intervals)-1]
	off := max(0, a.at+(b.at-a.at-dvrClockProbeSize)/2)
	off -= off % tsPacket
	points, err := s.sample(off)
	if err != nil {
		return err
	}
	if len(points) == 0 {
		return nil // The interval still contributes its raw clock distance.
	}
	s.elapsed -= tsClockDistance(b.dts, a.dts)
	last := a
	for _, point := range points {
		if point.at <= a.at || point.at >= b.at {
			continue
		}
		if err := s.measure(last, point, last.at >= off); err != nil {
			return err
		}
		last = point
	}
	covered := last.at >= off && b.at < off+dvrClockProbeSize
	if last == a && !covered {
		// There is no finer measurement here. Keep its raw clock distance
		// in the total but leave this interval out of the queue.
		s.elapsed += tsClockDistance(b.dts, a.dts)
		return nil
	}
	return s.measure(last, b, covered)
}

func (s *dvrClockScan) sample(off int64) ([]dvrClockPoint, error) {
	if s.reads == dvrClockReadLimit {
		return nil, ErrUnclearDVRClock
	}
	s.reads++
	data := make([]byte, min(dvrClockProbeSize, s.size-off))
	if _, err := s.file.ReadAt(data, off); err != nil {
		return nil, err
	}
	if !isTS(data) {
		return nil, ErrUnclearDVRClock
	}
	pmt, video := -1, -1
	var points []dvrClockPoint
	var pat, frame int64
	for at := 0; at+tsPacket <= len(data); at += tsPacket {
		p := data[at : at+tsPacket]
		if p[0] != 0x47 {
			return nil, ErrUnclearDVRClock
		}
		if p[1]&0x40 == 0 {
			continue
		}
		pid := int(p[1]&0x1f)<<8 | int(p[2])
		payload := tsPayload(p)
		switch {
		case pid == 0 && len(payload) > 0:
			if next := ownedParsePAT(payload); next >= 0 {
				if pmt >= 0 && pmt != next {
					return nil, ErrUnclearDVRClock
				}
				pmt, pat = next, off+int64(at)
			}
		case pid == pmt && video < 0:
			for next, stream := range ownedParsePMT(payload) {
				if stream.kind == "video" && (video < 0 || int(next) < video) {
					video = int(next)
				}
			}
		case pid == video && len(payload) >= 14 && payload[0] == 0 && payload[1] == 0 && payload[2] == 1 && payload[7]&0x80 != 0:
			dts := readPESTime(payload[9:14])
			if payload[7]>>6 == 3 && len(payload) >= 19 {
				dts = readPESTime(payload[14:19])
			}
			if len(points) > 0 {
				step := tsClockDistance(dts, points[len(points)-1].dts)
				if step > 0 && step <= 18000 {
					frame = step
				}
			}
			points = append(points, dvrClockPoint{at: off + int64(at), pat: pat,
				dts: dts, frame: frame, key: p[3]&0x20 != 0 && p[4] > 0 && p[5]&0x40 != 0})
		}
	}
	return points, nil
}

type dvrTimestampReader struct {
	file  io.ReaderAt
	size  int64
	spans []dvr.RecordingSpan
}

// DVRClockReader shifts only timestamps, keeping every byte range and
// continuity counter in its original place.
func DVRClockReader(file io.ReaderAt, size int64, spans []dvr.RecordingSpan) io.ReaderAt {
	if len(spans) == 0 {
		return file
	}
	return &dvrTimestampReader{file: file, size: size, spans: spans}
}

func (r *dvrTimestampReader) ReadAt(dst []byte, off int64) (int, error) {
	if off < 0 || off >= r.size || len(dst) == 0 || int64(len(dst)) <= r.spans[0].Offset-off {
		return r.file.ReadAt(dst, off)
	}
	start := off - off%tsPacket
	end := off + min(int64(len(dst)), r.size-off)
	end += (tsPacket - end%tsPacket) % tsPacket
	data := dst
	if start != off || end-off != int64(len(dst)) {
		data = make([]byte, end-start)
	}
	n, err := r.file.ReadAt(data, start)
	for i, span := range r.spans {
		from, to := max(0, span.Offset-start), int64(n)
		if i+1 < len(r.spans) {
			to = min(to, r.spans[i+1].Offset-start)
		}
		if from < to {
			shiftTSPackets(data[from:to], span.Delta, nil)
		}
	}
	skip := min(int64(n), off-start)
	wrote := copy(dst, data[skip:n])
	if wrote < len(dst) && err == nil {
		err = io.EOF
	}
	return wrote, err
}
