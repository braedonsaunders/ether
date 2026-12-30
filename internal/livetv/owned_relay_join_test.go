package livetv

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPressDuringSharedRecovery(t *testing.T) {
	var opens atomic.Int32
	client := &http.Client{Transport: lifecycleTransport(func(r *http.Request) (*http.Response, error) {
		opens.Add(1)
		return &http.Response{StatusCode: 503, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})}
	s := testService(t, Options{CanPlay: func(*core.User, bool, time.Time) bool { return false }, HTTPClient: client, Transcoder: &decisionTranscoder{}})
	src := StreamSource{ID: "one", Enabled: true, URL: "http://one.invalid/live"}
	c := Channel{ID: "news", Kind: "iptv", Enabled: true, StreamSources: []StreamSource{src}}
	viewer := func(id string) *session {
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		return &session{ctx: ctx, cancel: cancel, info: SessionInfo{ID: id, Channel: c}}
	}
	first := viewer("first")
	raw, _, headers, err := s.resolveSessionSource(t.Context(), first, c, &src)
	if err != nil {
		t.Fatal(err)
	}
	first.inputSource, first.inputURL, first.inputHeaders = src, raw, headers
	info := core.MediaInfo{Container: "mpegts"}
	dec, cut, _ := s.relayPlan(first, info)
	caps := relayCaps(first.caps)
	p := s.newRelayProducer(first, info, caps, dec, cut)
	p.tl.window = []*ownedSegment{{dur: cut, ext: "ts", data: []byte("last")}}
	p.tl.nextSeq, p.tl.lastAt, p.tl.lastDur = 1, time.Now(), cut
	p.tl.slates = nil
	p.tl.inputFailed = true
	sh := &sharedRelay{p: p, refs: 1, stop: func() {}}
	s.direct.relays = map[relayOutputKey]*sharedRelay{outputKey(first, caps, dec, cut): sh}
	if _, err := s.SaveChannel(t.Context(), Channel{ID: c.ID, Name: "News", Number: "1", Kind: "iptv", Enabled: true, StreamURL: src.URL}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Tune(t.Context(), &core.User{ID: 1}, c.ID, core.ClientCaps{}); err != core.ErrUnauthorized || sh.refs != 1 {
		t.Fatalf("unauthorized tune: %v", err)
	}
	second := viewer("second")
	defer s.revokeInput(second)
	other := viewer("different")
	other.caps.MaxHeight = 720
	if s.joinRecoveringRelay(other, src, headers) {
		t.Fatal("shared across output keys")
	}
	other.caps.MaxHeight = 0
	plugin := src
	plugin.streamOpenURL = "plugin://test/live"
	if s.joinRecoveringRelay(other, plugin, headers) {
		t.Fatal("shared plugin source")
	}
	sh.stopping = make(chan struct{})
	if s.joinRecoveringRelay(other, src, headers) {
		t.Fatal("joined stopping output")
	}
	sh.stopping = nil
	changed := src
	changed.URL += "/other"
	if s.joinRecoveringRelay(other, changed, headers) {
		t.Fatal("shared across inputs")
	}
	if s.joinRecoveringRelay(other, src, http.Header{"X-Source": {"changed"}}) {
		t.Fatal("shared across headers")
	}
	p.tl.inputFailed = false
	if s.joinRecoveringRelay(other, src, headers) {
		t.Fatal("changed healthy tune")
	}
	p.tl.inputFailed = true
	if err := s.startIPTV(t.Context(), second, nil); err != nil {
		t.Fatalf("second start: %v, %d extra opens", err, opens.Load())
	}
	if second.owned == nil || second.owned.tl != p.tl || sh.refs != 2 || opens.Load() != 0 {
		t.Fatalf("refs %d, extra opens %d", sh.refs, opens.Load())
	}
	s.sharedRelayLease(outputKey(first, caps, dec, cut), sh).close()
	if sh.refs != 1 {
		t.Fatal("first viewer took down the second")
	}
	third := viewer("third")
	if err := s.startIPTV(t.Context(), third, nil); err != nil {
		t.Fatal(err)
	}
	defer third.owned.close()
	// A web page has an output of its own, which no TV shares and which it
	// doesn't share with a TV.
	browserCaps := core.ClientCaps{Protocol: "vela", Platform: "web", NativeBrowserLiveHLS: true}
	webFirst := viewer("web-first")
	webFirst.caps = browserCaps
	webFirst.inputSource, webFirst.inputURL, webFirst.inputHeaders = src, raw, headers
	if s.joinRecoveringRelay(webFirst, src, headers) {
		t.Fatal("web page joined a TV's output")
	}
	webDec, webCut, _ := s.relayPlan(webFirst, info)
	webOut := s.newRelayProducer(webFirst, info, relayCaps(browserCaps), webDec, webCut)
	webOut.tl.window = []*ownedSegment{{dur: webCut, ext: "ts", data: []byte("last")}}
	webOut.tl.nextSeq, webOut.tl.lastAt, webOut.tl.lastDur = 1, time.Now(), webCut
	webOut.tl.slates = nil
	webOut.tl.inputFailed = true
	web := &sharedRelay{p: webOut, refs: 1, stop: func() {}}
	s.direct.mu.Lock()
	s.direct.relays[outputKey(webFirst, relayCaps(browserCaps), webDec, webCut)] = web
	s.direct.mu.Unlock()
	for _, leave := range []bool{true, false} {
		browser := viewer("browser")
		browser.caps = browserCaps
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- s.startIPTV(ctx, browser, nil) }()
		for {
			webOut.tl.mu.Lock()
			waiting := webOut.tl.openingDemand == 3
			webOut.tl.mu.Unlock()
			if waiting {
				break
			}
			select {
			case err := <-done:
				t.Fatalf("browser returned on one cut: %v", err)
			case <-time.After(time.Millisecond):
			}
		}
		if leave {
			cancel()
			if err := <-done; err == nil || web.refs != 1 || browser.owned != nil {
				t.Fatalf("cancel: %v, refs %d", err, web.refs)
			}
			webOut.tl.openingDemand = 0
			continue
		}
		webOut.tl.ingest(&ownedSegment{dur: webCut, ext: "ts", data: []byte("second")})
		select {
		case err := <-done:
			t.Fatalf("browser returned on two cuts: %v", err)
		default:
		}
		webOut.tl.ingest(&ownedSegment{dur: webCut, ext: "ts", data: []byte("third")})
		if err := <-done; err != nil || opens.Load() != 0 {
			t.Fatalf("browser: %v, provider requests %d", err, opens.Load())
		}
		browser.owned.close()
	}
	p.tl.ingest(&ownedSegment{dur: 2 * time.Second, ext: "ts", data: []byte("back")})
	if second.owned.tl.inputFailed {
		t.Fatal("viewer lost the returning media")
	}
	p.tl.fail(core.ErrNotAvailable)
	if second.owned.tl.err != core.ErrNotAvailable || s.joinRecoveringRelay(other, src, headers) {
		t.Fatal("failed recovery did not end for both")
	}
	second.owned.close()
	if sh.refs != 1 {
		t.Fatal("second viewer took the first one down")
	}
}

func TestRecoveringRelayAudioLists(t *testing.T) {
	box := []string{"aac", "mp3"}
	tv := []string{"aac", "ac3", "eac3", "mp3"}
	for _, tc := range []struct {
		name, codec                        string
		first, second                      []string
		stereo, join, runningDV, joiningDV bool
	}{
		{"wider audio and DV", "aac", box, tv, false, true, false, true},
		{"narrower audio and DV", "aac", tv, box, false, false, true, false},
		{"wider audio without required DV", "aac", box, tv, false, false, true, false},
		{"box first", "aac", box, tv, false, true, false, false},
		{"Google first", "aac", tv, box, false, false, false, false},
		{"surround", "ac3", tv, box, false, false, false, false},
		{"stereo only", "aac", box, tv, true, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testService(t, Options{Transcoder: &compatibilityTranscoder{}})
			src := StreamSource{ID: "one", URL: "http://one.invalid/live", Enabled: true}
			c := Channel{ID: "news", Kind: "iptv", Enabled: true, StreamSources: []StreamSource{src}}
			viewer := func(audio []string) *session {
				return &session{ctx: t.Context(), info: SessionInfo{Channel: c}, inputSource: src, inputURL: src.URL, caps: core.ClientCaps{Protocol: "jellyfin", Platform: "Android TV", Product: "Jellyfin for Android TV", VideoCodecs: []string{"h264", "hevc"}, AudioCodecs: audio, MaxBitrateKbps: 100000, HDR10: true}}
			}
			owner := viewer(tc.first)
			second := viewer(tc.second)
			owner.caps.DolbyVision, second.caps.DolbyVision = tc.runningDV, tc.joiningDV
			channels := 2
			if tc.stereo {
				channels = 6
				second.caps.ConvertSurroundAudio = true
			}
			info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "hevc", Width: 1280, Height: 720}, {Type: "audio", Codec: tc.codec, Channels: channels, SampleRate: 48000, BitrateKbps: 84}}}
			dec, cut, steady := s.relayPlan(owner, info)
			if steady || !dec.VideoCopy || !dec.AudioCopy {
				t.Fatalf("expected copy: %+v", dec)
			}
			caps := relayCaps(owner.caps)
			key := outputKey(owner, caps, dec, cut)
			p := s.newRelayProducer(owner, info, caps, dec, cut)
			p.shared = true
			p.tl.window = []*ownedSegment{{dur: cut, ext: "m4s", data: []byte("last")}}
			p.tl.inputFailed = true
			p.tl.lastAt = time.Now().Add(-10 * time.Second)
			sh := &sharedRelay{p: p, refs: 1, stop: func() {}}
			s.direct.relays = map[relayOutputKey]*sharedRelay{key: sh}
			first := s.sharedRelayLease(key, sh)
			joined := s.joinRecoveringRelay(second, src, nil)
			if joined != tc.join {
				t.Fatalf("joined=%v want %v", joined, tc.join)
			}
			if !joined {
				first.close()
				return
			}
			for _, codec := range []string{"ac3", "eac3"} {
				if codec == "eac3" {
					first.close()
				}
				updated, next := p.reopenPlan(mediaFormat{known: true, audio: []audioFormat{{codec: codec, channels: 6, rate: 48000}}})
				switched, _, _ := s.relayPlan(p.sess.Load(), updated)
				if p.sess.Load() != owner || next.AudioCopy || next.AudioCodec != "aac" || switched.AudioCopy || switched.AudioCodec != "aac" {
					t.Fatalf("%s format %+v switch %+v", codec, next, switched)
				}
			}
			second.owned.close()
			if len(s.direct.relays) != 0 {
				t.Fatal("last viewer did not release original key")
			}
		})
	}
}
