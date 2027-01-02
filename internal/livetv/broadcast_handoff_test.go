package livetv

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type budgetTranscoder struct{ *fakeTranscoder }

func (budgetTranscoder) ContinuousBudget() (float64, bool) { return 100, false }

func directHandoffSession(t *testing.T) (*Service, *session) {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(up.Close)
	s := testService(t, Options{Transcoder: budgetTranscoder{&fakeTranscoder{}}, HTTPClient: up.Client()})
	ctx := context.Background()
	if _, err := s.ImportSource(ctx, Source{ID: "acct", Name: "Provider", Playlist: "#EXTM3U\n#EXTINF:-1 tvg-id=\"one\",One\n" + up.URL + "/live/1.ts\n"}); err != nil {
		t.Fatal(err)
	}
	e, err := s.sourceEntry(ctx, "acct")
	if err != nil {
		t.Fatal(err)
	}
	e.limit = 1
	s.setSourceEntry("acct", e)
	cs, _ := s.Channels(ctx)
	c := cs[0]
	if err := normalizeStreamSources(&c); err != nil {
		t.Fatal(err)
	}
	direct := &session{info: SessionInfo{ID: "direct-session-0001", Channel: c}, user: core.User{ID: 1, IsOwner: true}, ready: true, inputSource: c.StreamSources[0], inputURL: c.StreamSources[0].URL, inputHeaders: http.Header{}, steadyRefused: steadyRefusedCapacity}
	direct.ctx, direct.cancel = context.WithCancel(ctx)
	t.Cleanup(direct.cancel)
	s.mu.Lock()
	s.sessions[direct.info.ID] = direct
	s.mu.Unlock()
	return s, direct
}

func TestSteadyHandoffDeclinesAudioOnly(t *testing.T) {
	s, direct := directHandoffSession(t)
	p := &relayProducer{info: core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "audio", Codec: "aac"}}}}
	now := time.Now()
	if p.churn(now) || !p.churn(now.Add(time.Minute)) {
		t.Fatal("expected the second stall to trigger a hand-off")
	}
	feed, err := s.steadyHandoff(t.Context(), direct, &p.info)
	if feed != nil {
		feed.Close()
	}
	if !errors.Is(err, core.ErrNotAvailable) || feed != nil {
		t.Errorf("audio-only hand-off got feed=%t err=%v", feed != nil, err)
	}
}

// A direct session handed off to Steady shares its provider connection: on a
// one-connection account the hand-off is admitted, and the Steady output
// reads the session's own resolved input. Sessions refused for reasons other
// than capacity are never handed off.
func TestSteadyHandoffSharesTheDirectConnection(t *testing.T) {
	s, direct := directHandoffSession(t)
	ctx, c := direct.ctx, direct.info.Channel

	// The viewer's app has a limit, so the channel's facts are kept under
	// another key than the shared output's.
	direct.caps.MaxBitrateKbps = 8000
	known := &core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1280, Height: 720, FrameRate: 59.94}, {Type: "audio", Codec: "ac3"}}}
	feed, err := s.steadyHandoff(ctx, direct, known)
	if err != nil {
		t.Fatalf("hand-off on a one-connection account: %v", err)
	}
	b := s.broadcasts.running(broadcastKey{channelID: c.ID})
	if b == nil {
		t.Fatal("no Steady output started")
	}
	if b.format.Height != 720 || b.format.FPSNum < 50 {
		t.Fatalf("a 720p channel at 59.94 pictures a second was handed off as %+v", b.format)
	}
	planner := b.planner.(*providerBroadcastPlanner)
	planner.mu.Lock()
	link := planner.primed
	if link == nil {
		link = planner.link
	}
	planner.mu.Unlock()
	if link == nil || link.ss.inputURL != direct.inputURL {
		t.Fatal("Steady output did not adopt the session's resolved input")
	}
	feed.Close()

	// A viewer whose 4K picture stands gets the channel in 1080p, at its own speed.
	uhd := &session{info: SessionInfo{ID: "direct-session-0003", Channel: c}, user: direct.user, ready: true, inputSource: direct.inputSource, inputURL: direct.inputURL, inputHeaders: http.Header{}, steadyRefused: steadyRefusedUHD, ctx: direct.ctx, cancel: direct.cancel}
	known.Streams[0].Width, known.Streams[0].Height, known.Streams[0].FrameRate = 3840, 2160, 60
	if feed, err = s.steadyHandoff(ctx, uhd, known); err != nil {
		t.Fatalf("hand-off of a 4K channel: %v", err)
	}
	if b := s.broadcasts.running(broadcastKey{channelID: c.ID}); b == nil || b.format.Height != 1080 || b.format.FPSNum < 60 {
		t.Fatalf("a 4K channel with 60 pictures a second was handed off as %+v", b)
	}
	feed.Close()
	known.Streams[0].ColorTransfer = "smpte2084"
	for _, known.Container = range []string{"mpegts", "hls"} {
		if _, err := s.steadyHandoff(ctx, uhd, known); !errors.Is(err, core.ErrNotAvailable) {
			t.Fatalf("a 4K HDR channel over %s handed off without a conversion of its colours: %v", known.Container, err)
		}
	}
	known.Container, known.Streams[0].ColorTransfer, uhd.copyFirst = "mpegts", "", true
	if _, err := s.steadyHandoff(ctx, uhd, known); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("a viewer who gets the source's own picture was handed off: %v", err)
	}

	hdr := &session{info: SessionInfo{ID: "direct-session-0002", Channel: c}, steadyRefused: steadyRefusedHDR, inputURL: direct.inputURL}
	if _, err := s.steadyHandoff(ctx, hdr, nil); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("HDR-refused session handed off: %v", err)
	}
}
