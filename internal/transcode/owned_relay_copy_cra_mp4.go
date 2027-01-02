package transcode

import (
	"bytes"
	"encoding/binary"
)

func craConfig(init []byte, c *CRASequence) bool {
	entries, err := initSampleEntries(init)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.box.typ != "hvc1" && e.box.typ != "hev1" {
			continue
		}
		box, ok := e.child(init, "hvcC")
		if !ok {
			return false
		}
		b := box.payload(init)
		if !hvcCComplete(b) || b[21]&3 != 3 {
			return false
		}
		arrays := int(b[22])
		b = b[23:]
		for range arrays {
			count := int(binary.BigEndian.Uint16(b[1:]))
			b = b[3:]
			for range count {
				size := int(binary.BigEndian.Uint16(b))
				b = b[2:]
				if size < 2 {
					return false
				}
				switch (b[0] >> 1) & 63 {
				case 33:
					if c.sps != nil {
						return false
					}
					c.sps = b[:size]
				case 34:
					if c.pps != nil {
						return false
					}
					c.pps = b[:size]
				}
				b = b[size:]
			}
		}
		return c.sps != nil && c.pps != nil
	}
	return false
}

func craUnits(sample []byte) [][]byte {
	var units [][]byte
	for len(sample) > 0 {
		if len(sample) < 6 {
			return nil
		}
		size := int(binary.BigEndian.Uint32(sample))
		if size < 2 || size > len(sample)-4 {
			return nil
		}
		units = append(units, sample[4:4+size])
		sample = sample[4+size:]
	}
	return units
}
func craSample(units [][]byte) []byte {
	var out []byte
	for _, u := range units {
		out = binary.BigEndian.AppendUint32(out, uint32(len(u)))
		out = append(out, u...)
	}
	return out
}

// Accept the HLS muxer's single video run with fragment-relative offsets.
func craRun(media []byte, id uint32) (dvFragment, mp4Box, *dvTrun) {
	var f dvFragment
	var traf mp4Box
	var run *dvTrun
	boxes, err := readBoxes(media, 0, len(media))
	if err != nil {
		return f, traf, nil
	}
	for i, b := range boxes {
		if b.typ != "moof" {
			continue
		}
		if i+1 >= len(boxes) || boxes[i+1].typ != "mdat" || run != nil {
			return f, traf, nil
		}
		f, err = parseFMP4FragmentLayout(media, b, boxes[i+1], id)
		if err != nil {
			return f, traf, nil
		}
		for _, t := range f.tracks {
			for _, r := range t.runs {
				if len(r.samples) == 0 {
					continue
				}
				if run != nil || r.box.hdr != 8 || b.hdr != 8 || t.box.hdr != 8 || f.mdat.hdr != 8 {
					return f, traf, nil
				}
				run, traf = r, t.box
			}
		}
	}
	return f, traf, run
}

func craRepeater(init, media []byte, id uint32) func(int) []byte {
	var c CRASequence
	_, _, r := craRun(media, id)
	if r == nil || !craConfig(init, &c) {
		return nil
	}
	at := r.start
	var first [][]byte
	for i, s := range r.samples {
		sample := media[at : at+s.size]
		at += s.size
		if i == 0 {
			sample = bytes.Clone(sample)
		}
		units := craUnits(sample)
		if !c.Read(units) {
			return nil
		}
		if i == 0 {
			first = units
		}
	}
	return func(i int) []byte { return craSample(c.Repeat(first, i)) }
}

// ResumeCRA starts a fresh sequence on the returning CRA. Absorb the
// removed leading pictures' decode durations into the first sample so
// subsequent pictures and the untouched audio retain their timestamps.
func ResumeCRA(init, media []byte) []byte {
	tracks, err := ParseDASHInit(init)
	if err != nil {
		return nil
	}
	var id uint32
	for _, tr := range tracks {
		if tr.Kind == "video" {
			id = tr.ID
		}
	}
	f, traf, r := craRun(media, id)
	if r == nil {
		return nil
	}
	start := r.start + r.samples[0].size
	units := craUnits(media[r.start:start])
	if !CRAtoBLA(units) {
		return nil
	}
	first := craSample(units)
	end, skip := start, 0
	for _, s := range r.samples[1:] {
		if !CRALeading(craUnits(media[end : end+s.size])) {
			break
		}
		end += s.size
		skip++
	}
	out := bytes.Clone(media)
	copy(out[r.start:], first)
	if skip == 0 {
		return out
	}
	be := binary.BigEndian
	old := r.box.payload(media)
	flags := be.Uint32(old)
	if flags&0x200 == 0 {
		return nil
	}
	step := r.stride
	var dur uint32
	if flags&0x100 == 0 {
		tfhd, ok := child(media, traf, "tfhd")
		if !ok {
			return nil
		}
		hdr := tfhd.payload(media)
		if len(hdr) < 12 || be.Uint32(hdr)&10 != 8 {
			return nil
		}
		dur = be.Uint32(hdr[8:])
	}
	p := bytes.Clone(old[:r.fields])
	be.PutUint32(p, flags|0x100)
	be.PutUint32(p[4:], uint32(len(r.samples)-skip))
	for i := range r.samples {
		row := old[r.fields+i*step : r.fields+(i+1)*step]
		d := dur
		if flags&0x100 != 0 {
			d = be.Uint32(row)
			row = row[4:]
		}
		if i > 0 && i <= skip {
			be.PutUint32(p[r.fields:], be.Uint32(p[r.fields:])+d)
			continue
		}
		p = be.AppendUint32(p, d)
		p = append(p, row...)
	}
	delta := len(p) - len(old)
	removed := end - start
	for _, b := range []mp4Box{traf, f.moof, r.box} {
		be.PutUint32(out[b.start:], uint32(b.end-b.start+delta))
	}
	be.PutUint32(out[f.mdat.start:], uint32(f.mdat.end-f.mdat.start-removed))
	for _, other := range f.runs {
		offset := other.start - f.moof.start + delta
		if other.start >= end {
			offset -= removed
		}
		if other == r {
			be.PutUint32(p[8:], uint32(offset))
		} else {
			be.PutUint32(other.box.payload(out)[8:], uint32(offset))
		}
	}
	// The source's sidx describes the old byte length. Drop it with the
	// optional segment prefix, as for the generated hold fragments.
	result := bytes.Clone(out[f.moof.start : r.box.start+8])
	result = append(result, p...)
	result = append(result, out[r.box.end:start]...)
	return append(result, out[end:f.mdat.end]...)
}
