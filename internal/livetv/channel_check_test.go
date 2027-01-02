package livetv

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type sampleTranscoder struct {
	*fakeTranscoder
	path string
}

func (t sampleTranscoder) FFprobePath() string { return t.path }

func TestPassiveChannelCheck(t *testing.T) {
	probe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("requires ffprobe")
	}
	generate := func(name string) []byte {
		b, err := exec.CommandContext(t.Context(), "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=s=160x90:r=25:d=2", "-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo:d=2", "-c:v", "mpeg2video", "-threads", "1", "-c:a", "aac", "-metadata", "service_name="+name, "-f", "mpegts", "-").Output()
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	var requests atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer up.Close()
	s := testService(t, Options{Transcoder: sampleTranscoder{&fakeTranscoder{}, probe}})
	ctx := t.Context()
	c, err := s.SaveChannel(ctx, Channel{ID: "sport", Number: "1", Kind: "iptv", Name: "Sport", Enabled: true, StreamURL: up.URL})
	if err != nil {
		t.Fatal(err)
	}
	if err := normalizeStreamSources(&c); err != nil {
		t.Fatal(err)
	}
	src := c.StreamSources[0]
	g := &inputGrant{service: s, histChannel: c.ID, histSrc: src}
	b := generate("Arena")
	tap := &upstreamTap{ring: b, written: int64(len(b)), ts: &tsSplicer{videoPID: 256}, refs: map[*inputGrant]struct{}{g: {}}}
	s.recordSourceHealth(c.ID, src, nil, true)
	s.history.checkSample(channelSample{grant: g, tap: tap})
	status := func() *playedMedia {
		t.Helper()
		rows, err := s.StreamSourceStatuses(ctx, c.ID)
		if err != nil || len(rows) != 1 {
			t.Fatal(rows, err)
		}
		return rows[0].Sample
	}
	m := status()
	if m == nil || m.Height != 90 || m.Width != 160 || m.Video != "mpeg2video" || m.Rate != 25 || m.Audio != "aac" || m.Channels != 2 || m.Station != "Arena" {
		t.Fatalf("played silent stereo: %+v", m)
	}
	if decodeSample(ctx, probe, b[:752], s.clockNow()) != nil {
		t.Fatal("short sample")
	}
	changed := generate("Coast")
	age := func() {
		s.history.update(c.ID, src, func(h *SourceHistory) { old := *h.Played; old.At = old.At.Add(-time.Minute); h.Played = &old })
	}
	age()
	s.history.checkSample(channelSample{grant: g, piece: changed})
	if m = status(); m == nil || m.Previous != "Arena" || m.Station != "Coast" || !m.Changed.Equal(m.At) {
		t.Fatalf("changed: %+v", m)
	}
	since := m.Changed
	age()
	s.history.checkSample(channelSample{grant: g, piece: changed})
	if m = status(); m.Previous != "Arena" || !m.Changed.Equal(since) {
		t.Fatal("change date moved", m)
	}
	if requests.Load() != 0 {
		t.Fatal("channel check contacted the provider")
	}
}

func TestChannelCheckWaitsForPlayback(t *testing.T) {
	now := time.Now()
	s := &Service{o: Options{Now: func() time.Time { return now }}}
	s.history.samples = make(chan channelSample, 3)
	src := StreamSource{ID: "live", URL: "https://example.invalid/1"}
	g := &inputGrant{service: s, histChannel: "one", histSrc: src, grantedAt: now}
	key := sourceHealthKey("one", src)
	s.history.entries.Store(key, &SourceHistory{LastPlayed: now.Add(-time.Hour)})
	g.offerSample(nil, nil)
	s.history.entries.Store(key, &SourceHistory{LastPlayed: now})
	g.radio = true
	g.offerSample(nil, nil)
	g.radio = false
	if len(s.history.samples) != 0 {
		t.Fatal("sample before playback or on radio")
	}
	g.offerSample(nil, nil)
	g.offerSample(nil, nil)
	if len(s.history.samples) != 1 {
		t.Fatal("expected one check per minute")
	}
	changed := src
	changed.URL += "new"
	if _, ok := s.sourceHistory("one", changed); ok {
		t.Fatal("replacement inherited the observation")
	}
}

func TestSampleNeverChangesOrder(t *testing.T) {
	now := time.Now()
	s := &Service{o: Options{Now: func() time.Time { return now }}}
	c := Channel{ID: "one", StreamSources: []StreamSource{{ID: "a", Enabled: true, URL: "https://a.invalid"}, {ID: "b", Enabled: true, URL: "https://b.invalid", Priority: 1}}}
	for i, src := range c.StreamSources {
		h := &SourceHistory{LastPlayed: now, MediaSeconds: 600, Stalls: int64(6 * i), Played: &playedMedia{At: now, Height: 720, Rate: 60, Channels: i * 2}}
		if i == 0 {
			h.TuneFacts = &tuneFacts{At: now.Add(-time.Minute), Info: core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Height: 720}, {Type: "audio", Codec: "aac", Channels: 2}}}}
		}
		s.history.entries.Store(sourceHealthKey(c.ID, src), h)
	}
	if got := s.rankInputs(c, "motion", true); len(got) != 2 || got[0].ID != "a" {
		t.Fatal("unknown audio penalized", got)
	}
}

func TestARescueAsksAHealthyBackupBeforeARestedPrimary(t *testing.T) {
	now := time.Date(2026, 11, 19, 18, 0, 0, 0, time.UTC)
	s := testService(t, Options{Now: func() time.Time { return now }})
	c := Channel{ID: "one", StreamSources: []StreamSource{
		{ID: "primary", Enabled: true, URL: "https://a.invalid"},
		{ID: "backup", Enabled: true, URL: "https://b.invalid", Priority: 1, AutoFrom: "donor"},
	}}
	s.recordSourceHealth(c.ID, c.StreamSources[0], errors.New("no picture"), false)
	s.recordSourceHealth(c.ID, c.StreamSources[1], nil, true)
	now = now.Add(time.Hour) // the primary has had its rest
	if state := s.sourceStatus(c.ID, c.StreamSources[0]).State; state != "retry_ready" {
		t.Fatal("primary", state)
	}
	if got := s.pressCandidates(c); len(got) != 2 || got[0].ID != "primary" {
		t.Fatal("a new press", got)
	}
	if got := s.orderedSourceCandidates(c); len(got) != 2 || got[0].ID != "backup" {
		t.Fatal("a rescue", got)
	}
}

func TestMultiProgramObservation(t *testing.T) {
	probe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("requires ffprobe")
	}
	data, err := exec.CommandContext(t.Context(), "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=s=160x90:r=25:d=2", "-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo:d=2", "-f", "lavfi", "-i", "anullsrc=r=48000:cl=mono:d=2", "-map", "0:v", "-map", "1:a", "-map", "2:a", "-program", "program_num=1:st=0:st=2", "-program", "program_num=2:st=1", "-c:v", "mpeg2video", "-threads", "1", "-c:a", "aac", "-f", "mpegts", "-").Output()
	if err != nil {
		t.Fatal(err)
	}
	if m := decodeSample(t.Context(), probe, data, time.Now()); m != nil {
		t.Fatal("combined unrelated programmes", m)
	}
}

func TestSampleDuringMediaDelivery(t *testing.T) {
	s := testService(t, Options{})
	g := &inputGrant{service: s, histChannel: "game", histSrc: StreamSource{ID: "main", URL: "https://a.invalid/live"}}
	at := s.clockNow().Add(-time.Second)
	s.recordSourceHealth(g.histChannel, g.histSrc, nil, true)
	s.history.recordSample(g, &playedMedia{At: at, Height: 720})
	if h, _ := s.sourceHistory(g.histChannel, g.histSrc); h.Played == nil || h.Played.Height != 720 {
		t.Fatal("segment delivery discarded a sample from this grant")
	}
	g.ctx = t.Context()
	cancelCtx, cancel := context.WithCancel(g.ctx)
	g.ctx = cancelCtx
	cancel()
	s.history.recordSample(g, &playedMedia{At: at.Add(time.Minute), Height: 1080})
	if h, _ := s.sourceHistory(g.histChannel, g.histSrc); h.Played.Height != 720 {
		t.Fatal("retired grant wrote a sample")
	}
}
