package livetv

import (
	"bytes"
	"time"
)

// inputGiven lets a converter's watchdog ask what the input of ss has handed to the
// reader that began after from: the media since the first full picture that carried its
// own description, and when that picture had gone in. No picture, no media: a provider
// that sends nothing, slowly, or a piece without a description never counts.
func (s *Service) inputGiven(ss *session) func(from time.Time) (media time.Duration, first time.Time) {
	return func(from time.Time) (time.Duration, time.Time) {
		g := s.healthGrant(ss)
		if g == nil {
			return 0, time.Time{}
		}
		g.mu.Lock()
		t, h := g.tap, g.hls
		g.mu.Unlock()
		switch {
		case h != nil:
			return h.givenSince(from)
		case t != nil:
			return t.givenSince(g, from)
		}
		return 0, time.Time{}
	}
}

func (t *upstreamTap) givenSince(g *inputGrant, from time.Time) (time.Duration, time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var reader *tapReader
	for rd := range t.active {
		if rd.g == g && !rd.began.Before(from) && !rd.pictureAt.IsZero() && (reader == nil || rd.off > reader.off) {
			reader = rd
		}
	}
	if reader == nil {
		return 0, time.Time{}
	}
	return time.Duration(t.clockAtLocked(reader.off)-reader.pictureClock) * time.Second / tsClockHz, reader.pictureAt
}

// notePictureLocked looks for the first keyframe that rd has been given whole and with
// its description.
func (t *upstreamTap) notePictureLocked(rd *tapReader) {
	if t.ts == nil || !rd.pictureAt.IsZero() {
		return
	}
	for i := 0; i+1 < len(t.marks); i++ {
		m, end := t.marks[i], t.marks[i+1].off // no later than the second picture after it
		if !m.key || m.entry < max(rd.start, rd.looked) {
			continue
		}
		if rd.off < end || m.entry < t.ringStartLocked() {
			return
		}
		rd.looked = m.entry + 1
		data := make([]byte, end-m.entry)
		for n := 0; n < len(data); {
			n += copy(data[n:], t.ring[(m.entry+int64(n))%int64(len(t.ring)):])
		}
		if f := inspectTS(data); f.width > 0 || f.video == "mpeg2video" && bytes.Contains(data, []byte{0, 0, 1, 0xb3}) {
			rd.pictureAt, rd.pictureClock = time.Now(), m.clock
			return
		}
	}
}

// hlsGiven is a segment that a reader has been given to its end.
type hlsGiven struct {
	at  time.Time
	dur time.Duration
}

const hlsGivenKept = 32

// gave notes such a segment. Sound in playlists of its own is no picture.
func (h *hlsInput) gave(raw string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, l := range h.lists {
		if h.demux.videoURL != "" && l.raw != h.demux.videoURL {
			continue
		}
		for _, sg := range l.last {
			if sg.url == raw {
				h.given = append(h.given[max(0, len(h.given)-hlsGivenKept+1):], hlsGiven{time.Now(), sg.dur})
				return
			}
		}
	}
}

func (h *hlsInput) givenSince(from time.Time) (media time.Duration, first time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, g := range h.given {
		if g.at.Before(from) {
			continue
		}
		if first.IsZero() {
			first = g.at
		}
		media += g.dur
	}
	return media, first
}
