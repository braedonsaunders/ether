package livetv

import (
	"bytes"
	"embed"
	"fmt"
	"time"
)

// One complete silent access unit per layout, generated offline with
// ffmpeg -f lavfi -i anullsrc=r=RATE:cl=CHANNELSc -c:a CODEC -b:a 192k.
// AAC uses the second ADTS frame (after the encoder identification).
// No encoder or provider is opened while the channel is down.
//
//go:embed owned_slate_silence/*
var silentUnits embed.FS

type holdSound struct {
	audioFormat
	unit            []byte
	samples, frames int
}

func silenceFor(a audioFormat, dur time.Duration) (holdSound, bool) {
	b, err := silentUnits.ReadFile(fmt.Sprintf("owned_slate_silence/%s_%d_%d", a.codec, a.rate, a.channels))
	if err != nil {
		return holdSound{}, false
	}
	samples := 1536
	if a.codec == "aac" {
		samples = 1024
	}
	count := int((int64(dur)*int64(a.rate) + int64(samples)*5e8) / (int64(samples) * 1e9))
	return holdSound{a, b, samples, count}, count > 0
}

func (a holdSound) duration() time.Duration {
	return time.Duration(a.frames*a.samples) * time.Second / time.Duration(a.rate)
}
func (a holdSound) ticks(samples int) int64 {
	return (int64(samples)*90000 + int64(a.rate)/2) / int64(a.rate)
}

// A PES can contain several audio frames. Use the last timestamp and
// count only complete frames after it. Never fill across a torn frame.
func (a holdSound) endPTS(data []byte) (int64, bool) {
	var pts int64
	var es []byte
	found := false
	for i := 0; i+tsPacket <= len(data); i += tsPacket {
		p := data[i : i+tsPacket]
		if uint16(p[1]&31)<<8|uint16(p[2]) != a.pid {
			continue
		}
		pl := tsPayload(p)
		if p[1]&64 != 0 {
			if len(pl) < 14 || pl[7]&128 == 0 || 9+int(pl[8]) > len(pl) {
				return 0, false
			}
			pts = int64(parsePESTime(pl[9:14]))
			es = es[:0]
			found = true
			pl = pl[9+int(pl[8]):]
		}
		if found {
			es = append(es, pl...)
		}
	}
	// A clock carried from a transport segment may have only the PMT.
	if a.rate == 0 {
		switch a.codec {
		case "aac":
			a.rate, _ = adtsParams(es)
		case "ac3", "eac3":
			a.rate, _ = ac3Params(es)
		}
		if a.rate == 0 {
			return 0, false
		}
	}
	samples := 0
	for len(es) > 0 {
		if len(es) < 7 || sniffAudioCodec(es) != a.codec {
			return 0, false
		}
		var size int
		switch a.codec {
		case "aac":
			if es[2]>>6 != 1 {
				return 0, false
			} // AAC LC
			size = int(es[3]&3)<<11 | int(es[4])<<3 | int(es[5]>>5)
			samples += 1024 * (1 + int(es[6]&3))
		case "ac3":
			code := int(es[4] & 63)
			kbps := [...]int{32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 384, 448, 512, 576, 640}
			if code/2 >= len(kbps) {
				return 0, false
			}
			size = 2 * (kbps[code/2] * 96000 / a.rate)
			if a.rate == 44100 {
				size += 2 * (code & 1)
			}
			samples += 1536
		case "eac3":
			if es[2]>>6 != 0 || es[4]>>6 == 3 {
				return 0, false
			}
			size = 2 * (1 + int(es[2]&7)<<8 + int(es[3]))
			samples += 256 * [...]int{1, 2, 3, 6}[es[4]>>4&3]
		}
		if size < 7 || size > len(es) {
			return 0, false
		}
		es = es[size:]
	}
	return pts + a.ticks(samples), samples > 0
}

func (a holdSound) appendTS(data []byte, pts int64) []byte {
	return a.appendTSFrom(data, pts, 0)
}

func (a holdSound) appendTSFrom(data []byte, pts int64, startFrame int) []byte {
	id := byte(0xbd)
	if a.codec == "aac" {
		id = 0xc0
	}
	size := len(a.unit) + 8
	for i := range a.frames {
		pes := append([]byte{0, 0, 1, id, byte(size >> 8), byte(size), 0x80, 0x80, 5, 0x21, 0, 1, 0, 1}, a.unit...)
		shiftPESTime(pes[9:14], pts+a.ticks((startFrame+i)*a.samples))
		for start := true; len(pes) > 0; start = false {
			p := bytes.Repeat([]byte{0xff}, tsPacket)
			p[0], p[1], p[2], p[3] = 0x47, byte(a.pid>>8), byte(a.pid), 0x10
			if start {
				p[1] |= 64
			}
			n := min(tsPacket-4, len(pes))
			if fill := tsPacket - 4 - n; fill > 0 {
				p[3] |= 32
				p[4] = byte(fill - 1)
				if fill > 1 {
					p[5] = 0
				}
			}
			copy(p[tsPacket-n:], pes[:n])
			data = append(data, p...)
			pes = pes[n:]
		}
	}
	return data
}
