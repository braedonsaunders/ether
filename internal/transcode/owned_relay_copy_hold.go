package transcode

import (
	"bytes"
	"encoding/binary"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// HoldAudio reads the codec configuration, since the sample entry alone
// can report stereo for a surround channel.
func HoldAudio(init []byte) (core.StreamInfo, bool) {
	var sound core.StreamInfo
	boxes, _ := readBoxes(init, 0, len(init))
	for _, box := range boxes {
		if box.typ != "moov" {
			continue
		}
		kids, _ := readBoxes(init, box.start+box.hdr, box.end)
		for _, trak := range kids {
			if trak.typ != "trak" {
				continue
			}
			ti, err := parseTrak(init, box, trak)
			if err != nil {
				return core.StreamInfo{}, false
			}
			if ti.Handler != "soun" {
				continue
			}
			if sound.Codec != "" {
				return core.StreamInfo{}, false
			}
			stsd, ok := path(init, trak, "mdia", "minf", "stbl", "stsd")
			if !ok {
				return core.StreamInfo{}, false
			}
			entries, err := readBoxes(init, stsd.start+stsd.hdr+8, stsd.end)
			if err != nil || len(entries) != 1 || mp4Audio(init, entries[0], &sound) != nil {
				return core.StreamInfo{}, false
			}
		}
	}
	return sound, sound.Codec != ""
}

// RepeatHEVCPicture builds a hold from the source random access picture without a new
// sample description. Unknown layouts, encrypted samples and dependent
// pictures cannot be used to keep a decoder alive.
func RepeatHEVCPicture(init, media []byte, duration time.Duration, silence []byte, samples uint32, next *func(int) []byte) []byte {
	tracks, err := ParseDASHInit(init)
	if err != nil || len(tracks) != 2 || len(silence) == 0 || duration <= 0 || duration > 3*time.Second {
		return nil
	}
	var video, audio DASHTrack
	for _, tr := range tracks {
		if tr.Kind == "video" {
			video = tr
		} else {
			audio = tr
		}
	}
	if !(strings.HasPrefix(video.Codec, "hvc1") || strings.HasPrefix(video.Codec, "hev1")) || video.Timescale == 0 || audio.Timescale == 0 || samples == 0 || (audio.Codec != "mp4a.40.2" && audio.Codec != "ac-3" && audio.Codec != "ec-3") {
		return nil
	}
	boxes, err := readBoxes(media, 0, len(media))
	if err != nil {
		return nil
	}
	var sample []byte
	for i, b := range boxes {
		if b.typ != "moof" || i+1 == len(boxes) || boxes[i+1].typ != "mdat" {
			continue
		}
		f, err := parseFMP4FragmentLayout(media, b, boxes[i+1], video.ID)
		if err != nil {
			return nil
		}
		for _, r := range f.runs {
			if len(r.samples) > 0 {
				sample = media[r.start : r.start+r.samples[0].size]
				break
			}
		}
		if sample != nil {
			break
		}
	}
	independent, cra := false, false
	for rest := sample; len(rest) > 0; {
		if len(rest) < 6 {
			return nil
		}
		n := int(binary.BigEndian.Uint32(rest))
		if n < 2 || n > len(rest)-4 {
			return nil
		}
		kind := (rest[4] >> 1) & 63
		if kind < 32 {
			if kind == 21 || kind >= 16 && kind <= 18 {
				cra = true
			} else if kind != 19 && kind != 20 {
				return nil
			}
			independent = true
		}
		rest = rest[n+4:]
	}
	if !independent {
		return nil
	}
	var repeat func(int) []byte
	if cra {
		repeat = craRepeater(init, media, video.ID)
		if repeat == nil {
			return nil
		}
		sample = repeat(1)
	}
	var out []byte
	for _, tr := range []DASHTrack{video, audio} {
		start, d, ok := FMP4TrackSpan(media, tr.ID, tr.DefaultDuration, 0)
		if !ok || d <= 0 || start < 0 {
			return nil
		}
		frag := audioFragment{track: tr.ID, base: start + d, hasFlags: true, flags: 0x02000000}
		data := sample
		ticks := uint32((duration*time.Duration(tr.Timescale) + time.Second/2) / time.Second)
		if tr.Kind == "video" {
			// A single two-second sample can stop the player’s audio clock.
			// Only IDRs can be duplicated without advancing picture order.
			n := 1
			if !cra && ticks >= 4 && len(sample) <= 4<<20 {
				n = 4
				data = bytes.Repeat(sample, n)
			}
			var prev uint32
			for i := 1; i <= n; i++ {
				end := uint32(uint64(ticks) * uint64(i) / uint64(n))
				frag.samples = append(frag.samples, fragSample{dur: end - prev, size: uint32(len(sample))})
				prev = end
			}
		} else {
			frames := int(ticks / samples)
			if frames == 0 || ticks%samples != 0 {
				return nil
			}
			data = bytes.Repeat(silence, frames)
			for range frames {
				frag.samples = append(frag.samples, fragSample{dur: samples, size: uint32(len(silence))})
			}
		}
		if tr.Kind == "video" && repeat != nil {
			vf := frag
			*next = func(i int) []byte {
				v := repeat(i)
				vf.samples = []fragSample{{dur: ticks, size: uint32(len(v))}}
				b := vf.moof()
				b = binary.BigEndian.AppendUint32(b, uint32(len(v)+8))
				b = append(b, "mdat"...)
				b = append(b, v...)
				return append(b, out[len(frag.moof())+8+len(data):]...)
			}
		}
		out = append(out, frag.moof()...)
		out = binary.BigEndian.AppendUint32(out, uint32(len(data)+8))
		out = append(out, "mdat"...)
		out = append(out, data...)
	}
	return out
}
