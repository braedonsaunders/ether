package transcode

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
)

// A card counts as silent once it has had silentLiveCard of a channel's film since the
// first full picture, and as much time for it. The time before that picture is the
// provider's.
func TestWhenACardCountsAsSilent(t *testing.T) {
	const s = time.Second
	for name, tc := range map[string]struct {
		opened, burst time.Duration // when the first picture went in, and how much with it
		speed         float64       // of the film after it
		silent        time.Duration // when the card counts as silent, zero never
	}{
		"a channel":                         {opened: s / 2, speed: 1, silent: s/2 + silentLiveCard},
		"much film at once":                 {burst: 10 * s, speed: 1, silent: silentLiveCard},
		"a provider that starts late":       {opened: 5 * s, speed: 1, silent: 5*s + silentLiveCard},
		"a provider that sends half of it":  {speed: 0.5, silent: 2 * silentLiveCard},
		"a provider that stops after a bit": {burst: silentLiveCard - s},
		"a provider that never sends":       {opened: time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				began := time.Now()
				given := func(from time.Time) (time.Duration, time.Time) {
					first := from.Add(tc.opened)
					if since := time.Since(first); since >= 0 {
						return tc.burst + time.Duration(tc.speed*float64(since)), first
					}
					return 0, time.Time{}
				}
				var got time.Duration
				for at := time.Duration(0); at < time.Minute; at += s / 10 {
					if cardIsSilent(given, began) {
						got = at
						break
					}
					time.Sleep(s / 10)
				}
				if got != tc.silent {
					t.Errorf("silent after %v, want %v", got, tc.silent)
				}
			})
		})
	}
	if cardIsSilent(nil, time.Now()) {
		t.Error("nobody told what the card was given")
	}
}

// liveCardRunner is a card that takes everything in and brings its first picture when it
// is told to, beside a processor that works.
type liveCardRunner struct {
	*fakeRunner
	picture chan struct{}
	mu      sync.Mutex
	started [][]string
}

func (r *liveCardRunner) Start(cmd Command) (Process, error) {
	r.mu.Lock()
	r.started = append(r.started, cmd.Args)
	r.mu.Unlock()
	encoder := argValue(cmd.Args, "-c:v")
	p := &fakeProc{done: make(chan struct{}), kill: make(chan struct{}), resumed: make(chan struct{}), args: cmd.Args, stderr: cmd.Stderr, last: -1}
	close(p.resumed)
	go func() {
		web := argValue(cmd.Args, "-hls_segment_filename") == ""
		if web {
			_, _ = cmd.Stdout.Write([]byte("header "))
		}
		if strings.HasSuffix(encoder, "_videotoolbox") {
			select {
			case <-p.kill:
				p.err = errors.New("signal: killed")
				close(p.done)
				return
			case <-r.picture:
			}
		}
		if web {
			_, _ = cmd.Stdout.Write(bytes.Repeat([]byte(encoder+" "), httpHeaderBytes))
			close(p.done)
			return
		}
		p.simulate(cmd, time.Millisecond, 20, 0, 0, -1, false, "")
	}()
	return p, nil
}

func (r *liveCardRunner) starts() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.started)
}

// A card that takes a channel in and gives no picture back never ends by itself. The
// processor goes on with that channel at the same place, once, and nobody else hears of
// it: the next start takes the card. A card whose provider is slow or silent, or that is
// only cold, keeps its channel.
func TestASilentCardLeavesTheChannelToTheProcessor(t *testing.T) {
	const much = 10 * silentLiveCard
	long := func() time.Time { return time.Now().Add(-time.Hour) }
	for name, tc := range map[string]struct {
		media   time.Duration
		first   func() time.Time // when the first picture went in
		film    bool
		without bool
		leaves  bool
	}{
		"takes everything in":              {media: much, first: long, leaves: true},
		"cold, with much film at once":     {media: much, first: time.Now},
		"the provider has sent too little": {media: silentLiveCard - 1, first: long},
		"the provider sends no picture":    {first: func() time.Time { return time.Time{} }},
		"a film":                           {media: much, first: long, film: true},
		"a channel that has left the card": {media: much, first: long, without: true},
	} {
		for _, protocol := range []string{core.ProtocolHLS, core.ProtocolHTTP} {
			t.Run(name+", "+protocol, func(t *testing.T) {
				t.Parallel()
				fr := &liveCardRunner{fakeRunner: newFakeRunner(), picture: make(chan struct{})}
				bus, rec := events.NewTestBus(t)
				m := newTestManager(t, fr.fakeRunner, config.Transcode{HWAccel: "auto"}, WithEvents(bus))
				var log lockedBuffer
				m.runner, m.log = fr, slog.New(slog.NewTextHandler(&log, nil))
				var looks atomic.Int64
				start := func(id string, without bool) (core.HLSSession, chan *httptest.ResponseRecorder) {
					hs, err := m.StartHLS(t.Context(), core.HLSRequest{SessionID: id, InputURL: "http://127.0.0.1/input", Protocol: protocol,
						LiveInput: !tc.film, OwnedRelay: !tc.film && protocol == core.ProtocolHLS, WithoutCard: without, SegmentDuration: 4 * time.Second,
						LiveInputGiven: func(time.Time) (time.Duration, time.Time) { looks.Add(1); return tc.media, tc.first() },
						Info:           core.MediaInfo{Container: "mpegts", Duration: time.Hour, Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080, FrameRate: 25}}},
						Decision:       core.Decision{Kind: core.DecisionTranscode, Container: ContainerMPEGTS, VideoCodec: "h264", AudioCodec: "aac", SubtitleStream: -1}})
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { hs.Close() })
					web := make(chan *httptest.ResponseRecorder, 1)
					if protocol == core.ProtocolHTTP {
						go func() {
							r := httptest.NewRecorder()
							hs.(core.HTTPSession).ServeHTTP(r, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
							web <- r
						}()
					}
					return hs, web
				}
				hs, web := start("channel", tc.without)
				if !tc.leaves {
					if !tc.film && !tc.without {
						waitFor(t, "some looks at the card", func() bool { return looks.Load() >= 5 })
					}
					waitFor(t, "a converter", func() bool { return len(fr.starts()) > 0 })
					close(fr.picture)
				}
				if protocol == core.ProtocolHTTP {
					r := <-web
					want := "header h264_videotoolbox "
					if tc.leaves || tc.without {
						want = "header libx264 "
					}
					if body := r.Body.String(); r.Code != http.StatusOK || !strings.HasPrefix(body, want) || strings.Count(body, "header") != 1 {
						t.Errorf("status %d, %d bytes that begin with %.40q, want %q", r.Code, len(body), body, want)
					}
				} else {
					if r := get(t, hs, 0); r.Code != http.StatusOK {
						t.Errorf("the first segment: %d", r.Code)
					}
					if left := hs.(*Session).LeftCard(); left != tc.leaves {
						t.Errorf("left the card: %v", left)
					}
				}

				starts := fr.starts()
				var encoders []string
				for _, args := range starts {
					encoders = append(encoders, argValue(args, "-c:v"))
				}
				want := []string{"h264_videotoolbox"}
				if tc.without {
					want[0] = "libx264"
				}
				if tc.leaves {
					want = append(want, "libx264")
				}
				if !slices.Equal(encoders, want) {
					t.Fatalf("converted by %v, want %v", encoders, want)
				}
				if tc.film && looks.Load() != 0 {
					t.Error("a film was looked at")
				}
				lines := strings.Count(log.String(), "no picture of this channel")
				if !tc.leaves {
					if lines != 0 || len(rec.OfType(events.EventPlaybackTranscodeFallback)) != 0 {
						t.Error("told about nothing")
					}
					return
				}
				rec.WaitFor(t, events.EventPlaybackTranscodeFallback, time.Minute)
				if told := len(rec.OfType(events.EventPlaybackTranscodeFallback)); lines != 1 || told != 1 {
					t.Errorf("%d lines and %d events, want one of each", lines, told)
				}
				if a, b := argValue(starts[0], "-start_number"), argValue(starts[1], "-start_number"); a != b {
					t.Errorf("goes on at segment %s, the card began at %s", b, a)
				}
				start("the next one", false)
				waitFor(t, "the next start", func() bool { return len(fr.starts()) > 2 })
				if next := argValue(fr.starts()[2], "-c:v"); next != "h264_videotoolbox" {
					t.Errorf("the next start is converted by %s", next)
				}
			})
		}
	}
}
