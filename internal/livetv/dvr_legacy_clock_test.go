package livetv

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

type recordingSampleCounter struct {
	io.ReaderAt
	reads int
	bytes int64
}

func (r *recordingSampleCounter) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.ReaderAt.ReadAt(p, off)
	r.reads++
	r.bytes += int64(n)
	return n, err
}

func TestDVRLegacyRecordingClockSamplesSparseFile(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	dir := t.TempDir()
	piecePath := filepath.Join(dir, "piece.ts")
	runDVRClockTool(t, ffmpeg, "-f", "lavfi", "-i", "color=size=64x64:rate=12", "-t", "2",
		"-c:v", "libx264", "-threads", "1", "-preset", "ultrafast", "-f", "mpegts", piecePath)
	piece, err := os.ReadFile(piecePath)
	if err != nil {
		t.Fatal(err)
	}
	padded := make([]byte, dvrClockProbeSize)
	copy(padded, piece)
	for at := len(piece); at < len(padded); at += tsPacket {
		copy(padded[at:], []byte{0x47, 0x1f, 0xff, 0x10})
	}
	file, err := os.Create(filepath.Join(dir, "sparse.ts"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	const size = int64(10<<30) / tsPacket * tsPacket
	const pictures = 1000 * time.Second
	if err := file.Truncate(size); err != nil {
		t.Fatal(err)
	}
	for i := range dvrClockProbes {
		off := (size - dvrClockProbeSize) * int64(i) / int64(dvrClockProbes-1)
		off -= off % tsPacket
		b := shiftTS(padded, off*90000*int64(pictures/time.Second)/size, nil)
		if _, err := file.WriteAt(b, off); err != nil {
			t.Fatal(err)
		}
	}
	counter := &recordingSampleCounter{ReaderAt: file}
	spans, err := FindDVRClockSpans(counter, size, pictures, 1)
	if err != nil || len(spans) != 0 || counter.reads != dvrClockProbes || counter.bytes != dvrClockProbes*dvrClockProbeSize {
		t.Fatalf("%d reads, %d bytes for a 10 GiB file, spans %v, error %v", counter.reads, counter.bytes, spans, err)
	}
}

// A virtual TS recording with one PES per 25 fps picture. Each part carries a
// constant rate of padding, so the fixture can change bitrate independently of the clock.
type clockFixturePart struct {
	seconds, packetsPerFrame int64
	shift                    int64 // ticks
}

type clockFixture struct {
	parts                   []clockFixturePart
	pat, pmt, null, payload []byte
	wide, damaged           bool
}

func (f clockFixture) keyPackets(part clockFixturePart) int64 {
	if f.wide {
		return (3<<19 + tsPacket - 1) / tsPacket // 1.5 MiB of TS packets
	}
	return part.packetsPerFrame
}

func (f clockFixture) ReadAt(dst []byte, off int64) (int, error) {
	at := off / tsPacket
	var frames int64
	var n int
	for _, part := range f.parts {
		keyPackets := f.keyPackets(part)
		packetsPerGOP := keyPackets + 24*part.packetsPerFrame
		packets := part.seconds * packetsPerGOP
		for at < packets && n < len(dst) {
			frame := frames + at/packetsPerGOP*25
			inFrame := at % packetsPerGOP
			key := inFrame < keyPackets
			if !key {
				frame += 1 + (inFrame-keyPackets)/part.packetsPerFrame
				inFrame = (inFrame - keyPackets) % part.packetsPerFrame
			}
			packet := f.null
			if f.wide && key {
				packet = f.payload
			}
			if !f.damaged || frame < 3 || frame >= 20 {
				switch inFrame {
				case 0:
					packet = f.pat
				case 1:
					packet = f.pmt
				case 2:
					dts := frame*3600 + part.shift + 60*90000
					randomAccess := key || !f.wide
					packet = makeSyntheticPES(256, 0xe0, dts, &dts, randomAccess && (!f.damaged || frame != 20))
				}
			}
			n += copy(dst[n:], packet)
			at++
		}
		if n == len(dst) {
			return n, nil
		}
		frames += part.seconds * 25
		at -= packets
	}
	return n, io.EOF
}

func TestDVRLegacyRecordingFindsSmallJumpsAcrossLongFiles(t *testing.T) {
	const twoHours = 7200
	const packets = 230
	const back = -44 * 90000
	for _, row := range []struct {
		name     string
		parts    []clockFixturePart
		mismatch time.Duration
	}{
		{"two hours 44 seconds back", []clockFixturePart{{3600, packets, 0}, {3600, packets, back}}, 0},
		{"six hours 44 seconds back", []clockFixturePart{{10800, packets, 0}, {10800, packets, back}}, 0},
		{"two hours five seconds back", []clockFixturePart{{3600, packets, 0}, {3600, packets, -5 * 90000}}, 0},
		{"near the start", []clockFixturePart{{8, packets, 0}, {twoHours - 8, packets, back}}, 0},
		{"near the end", []clockFixturePart{{twoHours - 8, packets, 0}, {8, packets, back}}, 0},
		{"two jumps", []clockFixturePart{{2400, packets, 0}, {2400, packets, back}, {2400, packets, back - 5*90000}}, 0},
		{"forward jump", []clockFixturePart{{3600, packets, 0}, {3600, packets, -back}}, 0},
		{"changing bitrate", []clockFixturePart{{2000, 40, 0}, {1600, 200, 0}, {3600, 40, 0}}, 0},
		{"budget exhausted", []clockFixturePart{{twoHours, packets, 0}}, 44 * time.Second},
	} {
		t.Run(row.name, func(t *testing.T) {
			f := clockFixture{parts: row.parts, pat: makeSyntheticPAT(4096), pmt: makeSyntheticPMT(4096, 256, 0),
				null: makeSyntheticTSPacket(8191, false, false, nil)}
			var size, seconds, shift int64
			var want []dvr.RecordingSpan
			for _, part := range row.parts {
				if part.shift != shift {
					want = append(want, dvr.RecordingSpan{Offset: size, Delta: -part.shift})
				}
				shift = part.shift
				size += part.seconds * 25 * part.packetsPerFrame * tsPacket
				seconds += part.seconds
			}
			reader := &recordingSampleCounter{ReaderAt: f}
			spans, err := FindDVRClockSpans(reader, size, time.Duration(seconds)*time.Second+row.mismatch, len(want)+1)
			if row.mismatch != 0 {
				if !errors.Is(err, ErrUnclearDVRClock) || len(spans) != 0 || reader.reads != dvrClockReadLimit {
					t.Fatalf("inconclusive scan: spans %v, error %v, reads %d", spans, err, reader.reads)
				}
			} else if err != nil || !slices.Equal(spans, want) {
				t.Fatalf("spans %v, want %v, error %v, reads %d", spans, want, err, reader.reads)
			}
			if reader.reads > dvrClockReadLimit || reader.bytes > dvrClockReadLimit*dvrClockProbeSize {
				t.Fatalf("read beyond the budget: %d reads, %d bytes", reader.reads, reader.bytes)
			}
		})
	}
}

func TestDVRLegacyRecordingKeepsLookingPastOddWindows(t *testing.T) {
	const back = -44 * 90000
	for _, row := range []struct {
		name                  string
		packets               int64
		wide, damaged, cancel bool
	}{
		{name: "1.5 MiB key pictures", packets: 230, wide: true},
		{name: "damaged pictures in the first sample", packets: 50, damaged: true},
		{name: "opposite jumps with matching total are unclear", packets: 230, cancel: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			parts := []clockFixturePart{{3600, row.packets, 0}, {3600, row.packets, back}}
			if row.cancel {
				parts = []clockFixturePart{{2400, row.packets, 0}, {2400, row.packets, back}, {2400, row.packets, 0}}
			}
			f := clockFixture{
				parts: parts, wide: row.wide, damaged: row.damaged,
				pat: makeSyntheticPAT(4096), pmt: makeSyntheticPMT(4096, 256, 0),
				null:    makeSyntheticTSPacket(8191, false, false, nil),
				payload: makeSyntheticTSPacket(256, false, false, nil),
			}
			packetsPerGOP := f.keyPackets(parts[0]) + 24*row.packets
			size := 7200 * packetsPerGOP * tsPacket
			reader := &recordingSampleCounter{ReaderAt: f}
			spans, err := FindDVRClockSpans(reader, size, 2*time.Hour, 2)
			if row.cancel {
				if !errors.Is(err, ErrUnclearDVRClock) || len(spans) != 0 {
					t.Fatalf("an equal total across two unverified interruptions is not a clean clock: %v, %v", spans, err)
				}
				return
			}
			want := []dvr.RecordingSpan{{Offset: 3600 * packetsPerGOP * tsPacket, Delta: -back}}
			if err != nil || !slices.Equal(spans, want) {
				t.Fatalf("spans %v, want %v, error %v, reads %d", spans, want, err, reader.reads)
			}
		})
	}
}
