package livetv

import (
	"bytes"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/transcode"
)

// repeatTS keeps the source's tables, parameter sets and complete opening
// random access picture. Replaying a converted picture, even in HEVC, can strand the decoder.
func repeatTS(seg *ownedSegment, dur time.Duration) (*slateClip, string) {
	b := seg.data
	pics := readTSPictures(b, "hevc")
	if len(seg.format.audio) != 1 {
		return nil, fmt.Sprintf("%d audio tracks", len(seg.format.audio))
	}
	if !pics.opens || pics.first < 0 {
		return nil, "parameter sets missing from first picture"
	}
	a, ok := silenceFor(seg.format.audio[0], dur)
	if !ok {
		return nil, soundReason(seg.format.audio[0])
	}
	end, ok := a.endPTS(b)
	if !ok {
		return nil, "incomplete or unsupported audio frames"
	}
	var video, es []byte
	for i := pics.first; i+tsPacket <= len(b); i += tsPacket {
		pkt := b[i : i+tsPacket]
		if int(pkt[1]&31)<<8|int(pkt[2]) != pics.pid {
			continue
		}
		pl := tsPayload(pkt)
		if pkt[1]&64 != 0 {
			if len(video) > 0 {
				break
			}
			if len(pl) < 14 || pl[7]&128 == 0 || 9+int(pl[8]) > len(pl) {
				return nil, "invalid video PES"
			}
			pl = pl[9+int(pl[8]):]
		}
		video = append(video, pkt...)
		es = append(es, pl...)
	}
	var vps, sps, pps, idr, cra bool
	for i := 0; i+5 < len(es); i++ {
		if es[i] != 0 || es[i+1] != 0 || es[i+2] != 1 {
			continue
		}
		switch (es[i+3] >> 1) & 63 {
		case 32:
			vps = true
		case 33:
			sps = true
		case 34:
			pps = true
		case 19, 20:
			idr = true
		case 16, 17, 18, 21:
			cra = true
		default:
			if (es[i+3]>>1)&63 < 32 {
				return nil, "dependent picture"
			}
		}
	}
	desc, _ := pictureDescription(es, "hevc")
	if !vps || !sps || !pps || !bytes.Equal(desc, pics.description) {
		return nil, "missing or changed VPS/SPS/PPS"
	}
	if !idr && !cra {
		return nil, "no random access picture"
	}
	// Carry the input's continuity counters across the boundary.
	cc := map[uint16]byte{}
	for i := 0; i+tsPacket <= len(b); i += tsPacket {
		pkt := b[i : i+tsPacket]
		if pkt[3]&16 != 0 {
			cc[uint16(pkt[1]&31)<<8|uint16(pkt[2])] = pkt[3] & 15
		}
	}
	delta := int64(seg.dur.Seconds()*90000 + 0.5)
	if cra {
		render := craVideo(b, pics.pid)
		if render == nil {
			return nil, "unsupported CRA headers"
		}
		tables := bytes.Clone(pics.tables)
		sound := a.appendTS(nil, end-delta)
		next := func(i int) []byte {
			data := append(bytes.Clone(tables), render(i)...)
			data = append(data, sound...)
			return shiftTS(data, delta, cc)
		}
		return &slateClip{ext: "ts", dur: a.duration(), repeat: next}, ""
	}
	data := pics.tables
	// Match the four IDRs in the fMP4 hold. Interleave the audio without
	// rounding its clock separately at each picture boundary.
	n := 1
	if a.frames >= 4 && len(video) <= 4<<20 {
		n = 4
	}
	for i := range n {
		offset := a.ticks(a.frames*a.samples) * int64(i) / int64(n)
		data = append(data, shiftTS(video, offset, map[uint16]byte{})...)
		start := a.frames * i / n
		part := a
		part.frames = a.frames*(i+1)/n - start
		data = part.appendTSFrom(data, end-delta, start)
	}
	return &slateClip{ext: "ts", data: shiftTS(data, delta, cc), dur: a.duration()}, ""
}

func (t *ownedTimeline) holdHEVCLocked(seg *ownedSegment) (*slateClip, string) {
	dur := min(2*time.Second, t.target)
	if seg.ext == "ts" {
		return repeatTS(seg, dur)
	}
	if seg.mapRes == "" {
		return nil, "no init"
	}
	init := t.resources[seg.mapRes].data
	tracks, _ := transcode.ParseDASHInit(init)
	n := 0
	for _, tr := range tracks {
		if tr.Kind == "audio" {
			n++
		}
	}
	if n != 1 {
		return nil, fmt.Sprintf("%d audio tracks", n)
	}
	sound, ok := transcode.HoldAudio(init)
	if !ok {
		return nil, "unsupported audio description"
	}
	a, ok := silenceFor(audioFormat{codec: sound.Codec, rate: sound.SampleRate, channels: sound.Channels}, dur)
	if !ok {
		return nil, soundReason(audioFormat{codec: sound.Codec, rate: sound.SampleRate, channels: sound.Channels})
	}
	dur = a.duration()
	unit := a.unit
	if sound.Codec == "aac" {
		unit = unit[7:]
	}
	var next func(int) []byte
	data := transcode.RepeatHEVCPicture(init, seg.data, dur, unit, uint32(a.samples), &next)
	if data == nil {
		return nil, "dependent picture or unsupported fragment"
	}
	return &slateClip{ext: "m4s", dur: dur, repeat: next, data: data, initRes: seg.mapRes, scales: mp4Timescales(init)}, ""
}

func soundReason(a audioFormat) string {
	return fmt.Sprintf("unsupported audio %s %d Hz %d channels", a.codec, a.rate, a.channels)
}

func (t *ownedTimeline) prepareHoldLocked() {
	if t.holdChecked {
		return
	}
	t.holdChecked = true
	last := t.window[len(t.window)-1]
	var reason string
	switch {
	case last.key.method != "":
		reason = "encrypted"
	case last.slate || last.data == nil:
		reason = "no source picture"
	default:
		t.heldPicture, reason = t.holdHEVCLocked(last)
	}
	if reason != "" {
		t.log.Info("copied HEVC hold unavailable", "reason", reason)
	}
}

// Only advance the last look on inputs observed sending continuously.
// An idle socket at the first look can equally be a paced burst. Once
// the tap learns a burst threshold, that threshold takes precedence.
func (t *ownedTimeline) observeBytesLocked(at time.Time) {
	if !at.After(t.lastBytes) {
		return
	}
	if t.lastBytes.IsZero() || at.Sub(t.lastBytes) >= lookMargin {
		t.steadySince = at
	}
	t.lastBytes = at
}

// holdAtLookLocked is called just before returning the playlist. On the
// TX1 the next request came after the sound had run dry. Count the cuts
// still to fetch and the unplayed part of the last fetch, then cover the
// next look only when the transport has actually stopped sending.
func (t *ownedTimeline) holdAtLookLocked(now time.Time) {
	if t.closed || t.recoveryFailed != nil || t.slates == nil || t.inputHealth == nil || len(t.pending) != 0 || t.inflight || t.looked.IsZero() || t.fetchedAt.IsZero() {
		return
	}
	interval := now.Sub(t.looked)
	if interval <= t.target/2 {
		t.crowded = now
	}
	if !t.crowded.IsZero() && now.Sub(t.crowded) < 2*t.target {
		interval = max(interval, t.target)
	}
	interval = min(interval, 2*t.target)
	unclaimed := t.elapsed - t.fetchedUntil
	remaining := max(0, t.fetchedDur-now.Sub(t.fetchedAt))
	if unclaimed+remaining > interval+lookMargin || t.inHandLocked(now) > interval+lookMargin {
		return
	}
	if t.slating > 0 && (t.heldPicture == nil || now.Sub(t.lastAt)+lookMargin < t.nextDueLocked()) {
		return
	}
	h, ok := t.inputHealth()
	if !ok || h.Kind != "ts" || h.ReserveDepth > 0 {
		return
	}
	steady := !t.steadySince.IsZero() && t.lastBytes.Sub(t.steadySince) >= t.target && h.normalCadence
	if !liveInputOutage(h, t.target) && !(h.silent() && steady) {
		return
	}
	if t.slating == 0 {
		t.prepareHoldLocked()
		if t.heldPicture == nil {
			return
		}
		if t.recoverySince.IsZero() {
			t.recoverySince = t.lastAt.Add(t.nextDueLocked())
		}
	}
	if t.publishSlateLocked() {
		t.wakeLocked()
	}
}

func (t *ownedTimeline) resumeCRALocked(seg *ownedSegment) {
	if t.heldPicture == nil || seg.key.method != "" || seg.ext != t.heldPicture.ext {
		return
	}
	var data []byte
	if seg.ext == "ts" {
		data = resumeCRAStream(seg.data)
	} else {
		data = transcode.ResumeCRA(t.resources[seg.mapRes].data, seg.data)
	}
	if data != nil {
		seg.data = data
	}
}
