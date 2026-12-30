package livetv

import (
	"bytes"
	"encoding/binary"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type craPES struct {
	start   int
	hdr     []byte
	payload []byte
}

func craPackets(data []byte, pid int) []craPES {
	var list []craPES
	for i := 0; i+tsPacket <= len(data); i += tsPacket {
		p := data[i : i+tsPacket]
		if int(p[1]&31)<<8|int(p[2]) != pid {
			continue
		}
		if p[1]&128 != 0 || p[3]&192 != 0 {
			return nil
		}
		pl := tsPayload(p)
		if p[1]&64 != 0 {
			if len(pl) < 14 || 9+int(pl[8]) > len(pl) || pl[7]&128 == 0 {
				return nil
			}
			n := 9 + int(pl[8])
			list = append(list, craPES{start: i, hdr: pl[:n]})
			pl = pl[n:]
		}
		if len(list) == 0 {
			return nil
		}
		q := &list[len(list)-1]
		q.payload = append(q.payload, pl...)
	}
	return list
}
func (p craPES) units() [][]byte {
	split := bytes.Split(p.payload, []byte{0, 0, 1})
	if len(split) < 2 || len(bytes.TrimRight(split[0], "\x00")) != 0 {
		return nil
	}
	for i := 1; i < len(split); i++ {
		if i+1 < len(split) && len(split[i]) > 0 && split[i][len(split[i])-1] == 0 {
			split[i] = split[i][:len(split[i])-1]
		}
		if len(split[i]) < 2 {
			return nil
		}
	}
	return split[1:]
}

// Preserve the first packet's PCR and random access flag. The PES may
// grow or shrink when a new POC changes the emulation prevention bytes.
func (p craPES) build(data []byte, units [][]byte) []byte {
	b := bytes.Clone(p.hdr)
	binary.BigEndian.PutUint16(b[4:6], 0)
	for _, u := range units {
		b = append(b, 0, 0, 0, 1)
		b = append(b, u...)
	}
	first := data[p.start : p.start+tsPacket]
	var adapt, out []byte
	if first[3]&32 != 0 && first[4] > 0 {
		adapt = first[5 : 5+int(first[4])]
	}
	for len(b) > 0 {
		pkt := bytes.Repeat([]byte{255}, tsPacket)
		copy(pkt, first[:4])
		pkt[3] = 16 | byte(len(out)/tsPacket&15)
		if len(out) > 0 {
			pkt[1] &= ^byte(64)
		}
		n := min(184, len(b))
		if len(adapt) > 0 {
			n = min(n, 183-len(adapt))
		}
		if n < 184 {
			pkt[3] |= 32
			pkt[4] = byte(183 - n)
			pkt[5] = 0
			copy(pkt[5:], adapt)
		}
		copy(pkt[tsPacket-n:], b[:n])
		b = b[n:]
		out = append(out, pkt...)
		adapt = nil
	}
	return out
}

func craVideo(data []byte, pid int) func(int) []byte {
	list := craPackets(data, pid)
	if len(list) == 0 {
		return nil
	}
	var seq transcode.CRASequence
	first := list[0].units()
	for _, p := range list {
		if !seq.Read(p.units()) {
			return nil
		}
	}
	// Keep only the random access picture, releasing the source cut.
	p := list[0]
	packet := bytes.Clone(data[p.start : p.start+tsPacket])
	p.start = 0
	p.payload = nil
	p.hdr = bytes.Clone(p.hdr)
	return func(i int) []byte { return p.build(packet, seq.Repeat(first, i)) }
}

func resumeCRAStream(data []byte) []byte {
	pid := readTSPictures(data, "hevc").pid
	list := craPackets(data, pid)
	if len(list) == 0 {
		return nil
	}
	units := list[0].units()
	if !transcode.CRAtoBLA(units) {
		return nil
	}
	video := list[0].build(data, units)
	end := len(data)
	for _, p := range list[1:] {
		if !transcode.CRALeading(p.units()) {
			end = p.start
			break
		}
	}
	out := bytes.Clone(data[:list[0].start])
	out = append(out, video...)
	for i := list[0].start; i+tsPacket <= end; i += tsPacket {
		p := data[i : i+tsPacket]
		if int(p[1]&31)<<8|int(p[2]) != pid {
			out = append(out, p...)
		}
	}
	return append(out, data[end:]...)
}
