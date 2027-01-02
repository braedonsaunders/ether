package livetv

import (
	"encoding/binary"
	"slices"

	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

func dvrTransportProgram(data []byte) *dvr.CaptureTSProgram {
	var program dvr.CaptureTSProgram
	for off := 0; off+tsPacket <= len(data); off += tsPacket {
		packet := data[off : off+tsPacket]
		if packet[0] != 0x47 || packet[1]&0x40 == 0 {
			continue
		}
		pid := uint16(packet[1]&0x1f)<<8 | uint16(packet[2])
		switch {
		case pid == 0:
			pat := ownedPSISection(tsPayload(packet), 0)
			// Only normalize a single program in a complete PAT and PMT.
			if len(pat) != 16 || pat[6] != 0 || pat[7] != 0 {
				return nil
			}
			program.Transport = binary.BigEndian.Uint16(pat[3:])
			program.ID = binary.BigEndian.Uint16(pat[8:])
			program.PMT = binary.BigEndian.Uint16(pat[10:]) & 0x1fff
			if program.ID == 0 || program.PMT < 0x20 || program.PMT == 0x1fff {
				return nil
			}
		case program.PMT != 0 && pid == program.PMT:
			pmt := ownedPSISection(tsPayload(packet), 2)
			if !dvrReadProgramMap(pmt, &program) {
				return nil
			}
			return &program
		}
	}
	return nil
}

func dvrReadProgramMap(pmt []byte, program *dvr.CaptureTSProgram) bool {
	if len(pmt) < 16 || pmt[6] != 0 || pmt[7] != 0 || binary.BigEndian.Uint16(pmt[3:]) != program.ID {
		return false
	}
	program.PCR = binary.BigEndian.Uint16(pmt[8:]) & 0x1fff
	end := len(pmt) - 4
	for off := 12 + int(binary.BigEndian.Uint16(pmt[10:])&0xfff); off < end; {
		if off+5 > end {
			return false
		}
		next := off + 5 + int(binary.BigEndian.Uint16(pmt[off+3:])&0xfff)
		if next > end {
			return false
		}
		pid := binary.BigEndian.Uint16(pmt[off+1:]) & 0x1fff
		_, codec := tsStreamCodec(pmt[off], pmt[off+5:next])
		if codec == "" || pid < 0x20 || pid == 0x1fff || pid == program.PMT {
			return false
		}
		program.Tracks = append(program.Tracks, dvr.CaptureTSTrack{PID: pid, Codec: codec})
		off = next
	}
	return len(program.Tracks) > 0
}

// dvrKeepTrackIDs preserves the program and track identities at a backup
// join. A different stream layout, split program tables or a PID collision
// leaves the piece in its original layout.
func dvrKeepTrackIDs(data []byte, source, output *dvr.CaptureTSProgram) []byte {
	if source == nil || output == nil || len(source.Tracks) != len(output.Tracks) {
		return nil
	}
	ids := map[uint16]uint16{source.PMT: output.PMT}
	targets := map[uint16]uint16{output.PMT: source.PMT}
	add := func(from, to uint16) bool {
		lastTo, fromUsed := ids[from]
		lastFrom, toUsed := targets[to]
		if (fromUsed && lastTo != to) || (toUsed && lastFrom != from) {
			return false
		}
		ids[from], targets[to] = to, from
		return true
	}
	for i, track := range source.Tracks {
		want := output.Tracks[i]
		if track.Codec != want.Codec || !add(track.PID, want.PID) {
			return nil
		}
	}
	if source.PCR != output.PCR &&
		(source.PCR < 0x20 || output.PCR < 0x20 || source.PCR == 0x1fff || output.PCR == 0x1fff) {
		return nil
	}
	if !add(source.PCR, output.PCR) {
		return nil
	}
	changed := source.ID != output.ID || source.Transport != output.Transport
	for from, to := range ids {
		changed = changed || from != to
	}
	if !changed {
		return nil
	}

	rewritten := append([]byte(nil), data...)
	for off := 0; off+tsPacket <= len(rewritten); off += tsPacket {
		packet := rewritten[off : off+tsPacket]
		if packet[0] != 0x47 {
			return nil
		}
		pid := binary.BigEndian.Uint16(packet[1:]) & 0x1fff
		to, mapped := ids[pid]
		if _, collides := targets[pid]; !mapped && collides {
			return nil
		}
		if mapped {
			dvrWritePID(packet[1:], to)
		}
		if packet[1]&0x40 == 0 {
			continue
		}
		switch pid {
		case 0:
			pat := ownedPSISection(tsPayload(packet), 0)
			if len(pat) != 16 || pat[6] != 0 || pat[7] != 0 ||
				binary.BigEndian.Uint16(pat[3:]) != source.Transport ||
				binary.BigEndian.Uint16(pat[8:]) != source.ID ||
				binary.BigEndian.Uint16(pat[10:])&0x1fff != source.PMT {
				return nil
			}
			binary.BigEndian.PutUint16(pat[3:], output.Transport)
			binary.BigEndian.PutUint16(pat[8:], output.ID)
			dvrWritePID(pat[10:], output.PMT)
			dvrPSIChecksum(pat)
		case source.PMT:
			pmt := ownedPSISection(tsPayload(packet), 2)
			current := dvr.CaptureTSProgram{ID: source.ID}
			if !dvrReadProgramMap(pmt, &current) || current.PCR != source.PCR || !slices.Equal(current.Tracks, source.Tracks) {
				return nil
			}
			binary.BigEndian.PutUint16(pmt[3:], output.ID)
			dvrWritePID(pmt[8:], output.PCR)
			off := 12 + int(binary.BigEndian.Uint16(pmt[10:])&0xfff)
			for _, track := range output.Tracks {
				dvrWritePID(pmt[off+1:], track.PID)
				off += 5 + int(binary.BigEndian.Uint16(pmt[off+3:])&0xfff)
			}
			dvrPSIChecksum(pmt)
		}
	}
	return rewritten
}

func dvrWritePID(field []byte, pid uint16) {
	binary.BigEndian.PutUint16(field, binary.BigEndian.Uint16(field)&0xe000|pid)
}

// MPEG-2 PSI sections use a non-reflected CRC-32 over the bytes before the CRC.
func dvrPSIChecksum(section []byte) {
	end := len(section) - 4
	crc := ^uint32(0)
	for _, b := range section[:end] {
		crc ^= uint32(b) << 24
		for range 8 {
			if crc&0x80000000 != 0 {
				crc = crc<<1 ^ 0x04c11db7
			} else {
				crc <<= 1
			}
		}
	}
	binary.BigEndian.PutUint32(section[end:], crc)
}
