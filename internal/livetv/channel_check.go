package livetv

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/mediaproc"
)

const sampleLimit = 2 << 20

// Only small facts survive a check. Never keep frames, provider addresses
// or a decoder's diagnostic text in the owner's channel record.
type playedMedia struct {
	At       time.Time `json:"at"`
	Width    int       `json:"width"`
	Height   int       `json:"height"`
	Rate     float64   `json:"rate"`
	Video    string    `json:"video"`
	Audio    string    `json:"audio,omitempty"`
	Channels int       `json:"channels,omitempty"`
	Station  string    `json:"station,omitempty"`
	Previous string    `json:"previous,omitempty"`
	Changed  time.Time `json:"changed,omitzero"`
}

type channelSample struct {
	grant *inputGrant
	tap   *upstreamTap
	piece []byte
}

// A busy history loop drops this observation. No queue of live streams.
func (g *inputGrant) offerSample(t *upstreamTap, piece []byte) {
	if g == nil || g.service == nil || g.finite || g.radio || g.histSrc.ID == "" || strings.HasPrefix(g.histChannel, directChannelPrefix) {
		return
	}
	now := g.service.clockNow()
	if now.UnixNano() < g.sampleAfter.Load() {
		return
	}
	h, ok := g.service.sourceHistory(g.histChannel, g.histSrc)
	if !ok || h.LastPlayed.IsZero() || h.LastPlayed.Before(g.grantedAt) || h.Played != nil && now.Sub(h.Played.At) < time.Minute {
		return
	}
	select {
	case g.service.history.samples <- channelSample{g, t, piece}:
		g.sampleAfter.Store(now.Add(time.Minute).UnixNano())
	default:
	}
}

func (a channelSample) data() []byte {
	if a.tap == nil {
		return a.piece[:min(len(a.piece), sampleLimit)]
	}
	t := a.tap
	if !t.mu.TryLock() {
		return nil
	}
	defer t.mu.Unlock()
	if t.ts == nil || t.ts.videoPID <= 0 || t.closed || len(t.ring) == 0 {
		return nil
	}
	if _, ok := t.refs[a.grant]; !ok {
		return nil
	}
	n := min(t.written-max(t.freshFrom, t.ringStartLocked()), int64(sampleLimit))
	if n <= 0 {
		return nil
	}
	b := make([]byte, n)
	at := (t.written - n) % int64(len(t.ring))
	k := copy(b, t.ring[at:])
	copy(b[k:], t.ring)
	return b
}

func (h *sourceHistoryStore) checkSample(a channelSample) {
	probe, ok := h.s.transcoder().(interface{ FFprobePath() string })
	if !ok || probe.FFprobePath() == "" {
		return
	}
	now := h.s.clockNow()
	g := a.grant
	m := decodeSample(h.s.serviceContext(), probe.FFprobePath(), a.data(), now)
	if m == nil {
		return
	}
	h.recordSample(g, m)
}

func (h *sourceHistoryStore) recordSample(g *inputGrant, m *playedMedia) {
	// Persist with the next ordinary history write. Updated decides whose
	// failure wins for a shared source, so a sample must never advance it.
	key := sourceHealthKey(g.histChannel, g.histSrc)
	h.mu.Lock()
	defer h.mu.Unlock()
	entry, ok := h.entries.Load(key)
	if !ok {
		return
	}
	v := *entry.(*SourceHistory)
	if g.ctx != nil && g.ctx.Err() != nil || v.LastPlayed.IsZero() || v.Played != nil && m.At.Sub(v.Played.At) < time.Minute {
		return
	}
	if old := v.Played; old != nil {
		if m.Station == "" {
			m.Station = old.Station
		}
		if m.Station == old.Station {
			m.Previous, m.Changed = old.Previous, old.Changed
		} else if old.Station != "" {
			m.Previous, m.Changed = old.Station, m.At
		}
	}
	v.Played = m
	h.entries.Store(key, &v)
}

func decodeSample(ctx context.Context, path string, data []byte, now time.Time) *playedMedia {
	if len(data) < tsPacket*4 {
		return nil
	}
	cmd := mediaproc.BackgroundCommandContext(ctx, 3*time.Second, path, "-v", "error", "-protocol_whitelist", "pipe", "-f", "mpegts", "-threads", "1", "-read_intervals", "%+1.5", "-show_entries", "program=program_id:program_tags=service_name:program_stream=index,codec_name,channels:frame=stream_index,media_type,best_effort_timestamp_time,width,height", "-of", "json", "pipe:0")
	cmd.Stdin = bytes.NewReader(data)
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var result struct {
		Programs []struct {
			Tags struct {
				Name string `json:"service_name"`
			}
			Streams []struct {
				Index    int
				Codec    string `json:"codec_name"`
				Channels int
			}
		}
		Frames []struct {
			Index         int    `json:"stream_index"`
			Type          string `json:"media_type"`
			PTS           string `json:"best_effort_timestamp_time"`
			Width, Height int
		}
	}
	if json.Unmarshal(out, &result) != nil || len(result.Programs) != 1 {
		return nil
	}
	m := &playedMedia{At: now}
	p := result.Programs[0]
	if name := strings.TrimSpace(p.Tags.Name); name != "" && len(name) <= 128 {
		m.Station = name
	}
	video, audio := -1, -1
	var first, last float64
	frames := 0
	for _, f := range result.Frames {
		if f.Type == "audio" && audio < 0 {
			audio = f.Index
		}
		if f.Type != "video" || f.Height <= 0 || f.Width <= 0 {
			continue
		}
		pts, err := strconv.ParseFloat(f.PTS, 64)
		if err != nil || math.IsNaN(pts) || math.IsInf(pts, 0) {
			continue
		}
		if video < 0 {
			video, first, m.Width, m.Height = f.Index, pts, f.Width, f.Height
		}
		if video != f.Index {
			continue
		}
		if frames > 0 && pts <= last {
			return nil
		}
		frames++
		last = pts
	}
	if frames < 5 || last-first < 0.25 {
		return nil
	}
	m.Rate = math.Round(100*float64(frames-1)/(last-first)) / 100
	for _, st := range p.Streams {
		if st.Index == video {
			m.Video = st.Codec
		}
		if st.Index == audio {
			m.Audio, m.Channels = st.Codec, st.Channels
		}
	}
	if m.Video == "" {
		return nil
	}
	return m
}
