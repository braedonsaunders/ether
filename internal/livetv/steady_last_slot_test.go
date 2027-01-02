package livetv

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type singleSteadyOutput struct{ *fakeTranscoder }

func (singleSteadyOutput) ContinuousBudget() (float64, bool) {
	return steadySoftwareCores1080p30, false
}

func TestSteadyCleanForcedLastSlot(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer up.Close()
	s := testService(t, Options{Transcoder: singleSteadyOutput{&fakeTranscoder{}}, HTTPClient: up.Client()})
	src := StreamSource{ID: "one", URL: up.URL + "/one.ts", Enabled: true}
	c := Channel{ID: "one", Kind: "iptv", Transcode: true, Enabled: true, StreamSources: []StreamSource{src}}
	s.noteSourceEvidence(c.ID, src, SourceEvidence{Media: 10 * time.Minute})
	info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Height: 1080, Width: 1920, FrameRate: 30}, {Type: "audio", Codec: "aac", Channels: 2}}}
	f := s.steadyShapeFor(&info).format
	if !s.preferSteadyAtTune(c, broadcastKey{channelID: c.ID}) {
		t.Fatal("forced channel bypassed shared conversion")
	}
	if code, _ := s.steadyAllocation(c, f); code != "" {
		ss := &session{info: SessionInfo{Channel: c}, inputSource: src, steadyRefused: code}
		dec, _, shared := s.relayPlan(ss, info)
		t.Fatalf("free slot declined (%s), viewer path copy=%t shared=%t kind=%v", code, dec.VideoCopy, shared, dec.Kind)
	}
}

func TestSteadyFullKeepsStalledCopy(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer up.Close()
	s := testService(t, Options{Transcoder: singleSteadyOutput{&fakeTranscoder{}}, HTTPClient: up.Client()})
	src := StreamSource{ID: "two", URL: up.URL + "/two.ts", Enabled: true}
	c := Channel{ID: "two", Kind: "iptv", Enabled: true, StreamSources: []StreamSource{src}}
	info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Height: 1080, Width: 1920, FrameRate: 30}, {Type: "audio", Codec: "aac", Channels: 2}}}
	key := broadcastKey{channelID: "one"}
	s.broadcasts.mu.Lock()
	s.broadcasts.outputs = map[broadcastKey]*broadcast{key: {format: s.steadyShapeFor(&info).format}}
	s.broadcasts.mu.Unlock()
	defer func() { s.broadcasts.mu.Lock(); delete(s.broadcasts.outputs, key); s.broadcasts.mu.Unlock() }()
	ss := &session{ctx: t.Context(), info: SessionInfo{ID: "direct-session-0002", Channel: c}, user: core.User{ID: 1, IsOwner: true}, inputSource: src, inputURL: src.URL, ready: true, steadyRefused: steadyRefusedCopy}
	relay := &tickingRelay{}
	ownedRelayFixture(t, s, ss, relay, core.Decision{Container: "mpegts", VideoCopy: true, AudioCopy: true}, relaySegment)
	if err := ss.owned.tl.waitStarted(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.noteSourceEvidence(c.ID, src, SourceEvidence{Media: time.Minute, Stalls: 1})
	if _, err := s.steadyHandoff(t.Context(), ss, &info); !errors.Is(err, core.ErrStreamLimit) {
		t.Fatalf("handoff with full server: %v", err)
	}
	p := ss.owned.relay
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.hls != relay || !p.dec.VideoCopy || p.steady != nil {
		t.Fatal("lost running copy")
	}
}

func TestSteadySingleStallAndRecoveredOpen(t *testing.T) {
	s := testService(t, Options{Transcoder: &decisionTranscoder{}})
	src := StreamSource{ID: "one", URL: "http://127.0.0.1:1/one.ts", Enabled: true}
	c := Channel{ID: "one", Kind: "iptv", Enabled: true, StreamSources: []StreamSource{src}}
	s.noteSourceEvidence(c.ID, src, SourceEvidence{Media: time.Minute, Stalls: 1})
	s.noteSourceOpen(c.ID, src, providerResponseError(502), false, time.Time{})
	s.noteSourceOpen(c.ID, src, nil, true, time.Time{})
	ss := &session{info: SessionInfo{Channel: c}, inputSource: src}
	info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Height: 720, Width: 1280}, {Type: "audio", Codec: "aac", Channels: 2, Default: true}}}
	dec, _, _ := s.relayPlan(ss, info)
	if !dec.VideoCopy || s.preferSteadyAtTune(c, broadcastKey{channelID: c.ID}) {
		t.Fatal("prior stall and recovered open forced conversion")
	}
}
