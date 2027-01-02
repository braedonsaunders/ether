// Package pgssub writes Blu-ray picture subtitles for tests: FFmpeg reads
// them, and cannot make them.
package pgssub

import (
	"bytes"
	"encoding/binary"
)

// Bars is a track that shows one white bar near the bottom of a 1920x1080
// picture from each event's first second to its second.
func Bars(events ...[2]int) []byte {
	const width, height, x, y = 1200, 120, 360, 900
	var out bytes.Buffer
	u16 := func(v int) []byte { return binary.BigEndian.AppendUint16(nil, uint16(v)) }
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	segment := func(at int, kind byte, body []byte) {
		out.WriteString("PG")
		out.Write(binary.BigEndian.AppendUint32(nil, uint32(at*90000)))
		out.Write(make([]byte, 4))
		out.WriteByte(kind)
		out.Write(u16(len(body)))
		out.Write(body)
	}
	window := join([]byte{1, 0}, u16(x), u16(y), u16(width), u16(height))
	// A line is one run of colour 1, then the end of the line.
	line := join([]byte{0, 0xc0 | width>>8, width & 0xff, 1, 0, 0})
	lines := bytes.Repeat(line, height)
	size := len(lines) + 4
	composition := 0
	for _, event := range events {
		segment(event[0], 0x16, join(u16(1920), u16(1080), []byte{0x10}, u16(composition), []byte{0x80, 0, 0, 1}, u16(0), []byte{0, 0}, u16(x), u16(y)))
		segment(event[0], 0x17, window)
		segment(event[0], 0x14, []byte{0, 0, 1, 235, 128, 128, 255})
		segment(event[0], 0x15, join(u16(0), []byte{0, 0xc0, byte(size >> 16), byte(size >> 8), byte(size)}, u16(width), u16(height), lines))
		segment(event[0], 0x80, nil)
		segment(event[1], 0x16, join(u16(1920), u16(1080), []byte{0x10}, u16(composition+1), []byte{0, 0, 0, 0}))
		segment(event[1], 0x17, window)
		segment(event[1], 0x80, nil)
		composition += 2
	}
	return out.Bytes()
}
