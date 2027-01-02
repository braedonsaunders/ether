package transcode

import (
	"bytes"
	"math/bits"
)

// CRASequence tracks the unwrapped display order across a single open GOP.
// Its first access unit supplies the slices for all held pictures.
type CRASequence struct {
	sps, pps                    []byte
	width, address, extra       int
	separate, dependent, output bool
	spsID, ppsID                uint64
	sets                        []bool
	prev, high                  int
	seen                        bool
	slices                      []craSlice
}
type craSlice struct{ index, pos int }

// An IRAP may retain references for later pictures (H.265 8.3.2).
// Reject predicted sets and any entry used by the current picture.
func readCRASet(r *bitReader, index int) (unused, ok bool) {
	if index > 0 && r.flag() {
		return false, false
	}
	count := r.ue() + r.ue()
	if count > 16 {
		return false, false
	}
	unused = true
	for range count {
		r.ue()
		if r.flag() {
			unused = false
		}
	}
	return unused, r.err == nil
}

func (c *CRASequence) configure() bool {
	if len(c.sps) < 3 || len(c.pps) < 3 {
		return false
	}
	r := &bitReader{b: rbsp(c.sps[2:])}
	r.skip(4)
	sub := int(r.u(3))
	if sub > 6 {
		return false
	}
	r.skip(1)
	r.skip(96)
	var flags [6]int
	for i := 0; i < sub; i++ {
		flags[i] = int(r.u(2))
	}
	if sub > 0 {
		r.skip(2 * (8 - sub))
	}
	for _, f := range flags {
		if f&2 != 0 {
			r.skip(88)
		}
		if f&1 != 0 {
			r.skip(8)
		}
	}
	c.spsID = r.ue()
	chroma := r.ue()
	if c.spsID > 15 || chroma > 3 {
		return false
	}
	c.separate = chroma == 3 && r.flag()
	w, h := r.ue(), r.ue()
	if w == 0 || h == 0 || w > 65535 || h > 65535 {
		return false
	}
	if r.flag() {
		for range 4 {
			r.ue()
		}
	}
	r.ue()
	r.ue()
	c.width = int(r.ue()) + 4
	if c.width > 16 {
		return false
	}
	start := sub
	if r.flag() {
		start = 0
	}
	for i := start; i <= sub; i++ {
		r.ue()
		r.ue()
		r.ue()
	}
	log := r.ue() + 3 + r.ue()
	if log < 4 || log > 6 {
		return false
	}
	size := uint64(1) << log
	c.address = bits.Len64(((w+size-1)/size)*((h+size-1)/size) - 1)
	for range 4 {
		r.ue()
	}
	scalingListEnabled := r.flag()
	if scalingListEnabled {
		scalingListDataPresent := r.flag()
		if scalingListDataPresent {
			return false
		}
	}
	r.skip(2)
	if r.flag() {
		r.skip(8)
		r.ue()
		r.ue()
		r.skip(1)
	}
	count := r.ue()
	if count > 64 {
		return false
	}
	for i := 0; i < int(count); i++ {
		unused, ok := readCRASet(r, i)
		if !ok {
			return false
		}
		c.sets = append(c.sets, unused)
	}
	if r.flag() || r.err != nil {
		return false
	} // long-term references
	r = &bitReader{b: rbsp(c.pps[2:])}
	c.ppsID = r.ue()
	if c.ppsID > 63 || r.ue() != c.spsID {
		return false
	}
	c.dependent = r.flag()
	c.output = r.flag()
	c.extra = int(r.u(3))
	return r.err == nil
}

func (c *CRASequence) slice(n []byte, key, first bool) (int, int, bool) {
	r := &bitReader{b: rbsp(n[2:])}
	if r.flag() != first {
		return 0, 0, false
	}
	if key {
		r.skip(1)
	}
	if r.ue() != c.ppsID {
		return 0, 0, false
	}
	if !first {
		dep := c.dependent && r.flag()
		if r.u(c.address) == 0 {
			return 0, 0, false
		}
		if dep {
			return -1, 0, r.err == nil
		}
	}
	r.skip(c.extra)
	kind := r.ue()
	if kind > 2 || key && kind != 2 {
		return 0, 0, false
	}
	if c.output && !r.flag() {
		return 0, 0, false
	}
	if c.separate {
		r.skip(2)
	}
	pos := r.pos
	poc := int(r.u(c.width))
	if key {
		if r.flag() {
			if len(c.sets) == 0 {
				return 0, 0, false
			}
			idx := r.u(bits.Len(uint(len(c.sets) - 1)))
			if idx >= uint64(len(c.sets)) || !c.sets[idx] {
				return 0, 0, false
			}
		} else if unused, ok := readCRASet(r, len(c.sets)); !ok || !unused {
			return 0, 0, false
		}
	}
	return pos, poc, r.err == nil && r.pos < len(r.b)*8
}

// Read one picture in decode order. The previous Tid0 picture, excluding
// leading and non-reference pictures, anchors the signed POC difference.
func (c *CRASequence) Read(units [][]byte) bool {
	kind, tid, poc := -1, 0, 0
	for i, n := range units {
		if len(n) < 2 || n[0]&129 != 0 || n[1]>>3 != 0 || n[1]&7 == 0 {
			return false
		}
		k := int(n[0] >> 1)
		if k >= 32 {
			var dst *[]byte
			switch k {
			case 33:
				dst = &c.sps
			case 34:
				dst = &c.pps
			case 32, 35, 38, 39, 40:
				continue
			default:
				return false
			}
			if *dst != nil && !bytes.Equal(*dst, n) {
				return false
			}
			*dst = n
			continue
		}
		first := kind < 0
		if first {
			kind, tid = k, int(n[1]&7)-1
			if !c.seen && ((kind != 21 && (kind < 16 || kind > 18)) || tid != 0 || !c.configure()) || c.seen && kind > 9 {
				return false
			}
		} else if k != kind || int(n[1]&7) != tid+1 {
			return false
		}
		pos, p, ok := c.slice(n, !c.seen, first)
		if !ok {
			return false
		}
		if pos < 0 {
			continue
		}
		if !first && p != poc {
			return false
		}
		poc = p
		if !c.seen {
			c.slices = append(c.slices, craSlice{i, pos})
		}
	}
	if kind < 0 {
		return false
	}
	if !c.seen {
		c.seen = true
		c.prev = poc
		c.high = poc
		return true
	}
	mod := 1 << c.width
	diff := poc - (c.prev & (mod - 1))
	if diff <= -mod/2 {
		diff += mod
	} else if diff > mod/2 {
		diff -= mod
	}
	value := c.prev + diff
	c.high = max(c.high, value)
	if tid == 0 && (kind == 1 || kind == 3 || kind == 5) {
		c.prev = value
	}
	return c.high+1-c.prev <= mod/2
}

func (c *CRASequence) Repeat(first [][]byte, number int) [][]byte {
	out := append([][]byte(nil), first...)
	// BLA marks a new sequence on return. If this is the only
	// picture group before the next outage, advance it as a CRA
	// for the repeats, including the dependent slice segments.
	for i, n := range out {
		if k := n[0] >> 1; k >= 16 && k <= 18 {
			out[i] = bytes.Clone(n)
			out[i][0] = 21 << 1
		}
	}
	for _, s := range c.slices {
		n := out[s.index]
		b := rbsp(n[2:])
		for j := 0; j < c.width; j++ {
			at := s.pos + j
			mask := byte(128 >> (at % 8))
			b[at/8] &= ^mask
			if (c.high+number)&(1<<(c.width-1-j)) != 0 {
				b[at/8] |= mask
			}
		}
		v := bytes.Clone(n[:2])
		zeros := 0
		for _, x := range b {
			if zeros == 2 && x <= 3 {
				v = append(v, 3)
				zeros = 0
			}
			if x == 0 {
				zeros++
			} else {
				zeros = 0
			}
			v = append(v, x)
		}
		out[s.index] = v
	}
	return out
}

// CRAtoBLA starts a new sequence without discarding pictures still in
// the decoder. Leading pictures are removed by the container writer.
func CRAtoBLA(units [][]byte) bool {
	found := false
	for i, n := range units {
		if len(n) < 2 {
			return false
		}
		k := (n[0] >> 1) & 63
		if k >= 32 {
			continue
		}
		if k != 21 || len(n) < 3 || (n[2]&128 != 0) == found {
			return false
		}
		b := bytes.Clone(n)
		b[0] = 18 << 1
		b[2] &= ^byte(64)
		units[i] = b
		found = true
	}
	return found
}
func CRALeading(units [][]byte) bool {
	for _, n := range units {
		if len(n) < 2 {
			return false
		}
		if k := (n[0] >> 1) & 63; k < 32 {
			return k >= 6 && k <= 9
		}
	}
	return false
}
