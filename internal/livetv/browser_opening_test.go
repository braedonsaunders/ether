package livetv

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaproc"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// A browser opens a converted channel with enough in hand to never run dry, and by
// DASH's clock every piece of its first list may be fetched, also one that was made
// ahead of time.
func TestABrowserOpensAConvertedChannelWithEnoughInHand(t *testing.T) {
	m, ffmpeg := steadyBridgeTestManager(t)
	input := filepath.Join(t.TempDir(), "input.ts")
	if out, err := mediaproc.CommandContext(t.Context(), time.Minute, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=128x72:rate=25", "-f", "lavfi", "-i", "sine=sample_rate=48000",
		"-t", "40", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "25", "-b:v", "400k", "-c:a", "aac", "-muxrate", "800k", "-f", "mpegts", input).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	media, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	const rate = 800_000 / 8
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ahead := 1.0
		if strings.HasPrefix(r.URL.Path, "/ahead") {
			ahead = 10
		}
		w.Header().Set("Content-Type", "video/mp2t")
		for began, n := time.Now(), 0; r.Context().Err() == nil; time.Sleep(20 * time.Millisecond) {
			due := min(len(media), int((time.Since(began).Seconds()+ahead)*rate)/188*188)
			if due > n {
				if _, err := w.Write(media[n:due]); err != nil {
					return
				}
				w.(http.Flusher).Flush()
				n = due
			}
		}
	}))
	defer up.Close()
	s := testService(t, Options{HTTPClient: up.Client(), Transcoder: m, Stability: func() string { return stabilityBalanced }})
	if _, err := s.ImportSource(t.Context(), Source{ID: "p", Name: "P", MaxConnections: 4, Playlist: "#EXTM3U\n#EXTINF:-1 tvg-id=\"a\",ahead\n" + up.URL + "/ahead.ts\n#EXTINF:-1 tvg-id=\"b\",pace\n" + up.URL + "/pace.ts\n"}); err != nil {
		t.Fatal(err)
	}
	channels, err := s.Channels(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := openingLead(s.latencyPolicy().SegmentDuration())
	user := &core.User{ID: 1, IsOwner: true}
	t.Run("opened", func(t *testing.T) {
		for _, c := range channels {
			c.Transcode = true
			if c, err = s.SaveChannel(t.Context(), c); err != nil {
				t.Fatal(err)
			}
			t.Run(c.Name, func(t *testing.T) {
				t.Parallel()
				began := time.Now()
				info, err := s.Tune(t.Context(), user, c.ID, core.ClientCaps{ClientID: c.Name, Protocol: "plex", Product: "Plex Web", Platform: "Chrome",
					VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, HLSContainers: []string{"mpegts", "mp4"}, MaxHeight: 1080, MaxBitrateKbps: 8000})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Stop(t.Context(), info.ID, user)
				rec := httptest.NewRecorder()
				if err := s.ServeDASH(rec, httptest.NewRequest("GET", "/start.mpd", nil), info.ID, user); err != nil {
					t.Fatal(err)
				}
				at, err := time.Parse(time.RFC3339Nano, regexp.MustCompile(`availabilityStartTime="([^"]+)"`).FindStringSubmatch(rec.Body.String())[1])
				if err != nil {
					t.Fatal(err)
				}
				now := time.Since(at)
				took := time.Since(began)
				video, _, _ := strings.Cut(rec.Body.String(), "</AdaptationSet>")
				var held, end time.Duration
				for _, piece := range regexp.MustCompile(`<S t="(\d+)" d="(\d+)"`).FindAllStringSubmatch(video, -1) {
					start, _ := strconv.ParseInt(piece[1], 10, 64)
					length, _ := strconv.ParseInt(piece[2], 10, 64)
					held, end = held+time.Duration(length), time.Duration(start+length)
				}
				if held < want && took > want+2*time.Second {
					// The wait for it has a limit, and a slow machine can reach that.
					t.Skipf("%s in hand after %s: too slow a machine to tell", held, took)
				}
				if held < want {
					t.Errorf("the first list holds %s, want %s", held, want)
				}
				if end > now+time.Millisecond { // the clocks of a machine agree no closer than that
					t.Errorf("the newest piece ends %s after the start of the clock, where it is only %s", end, now)
				}
				list := httptest.NewRecorder()
				s.ServePlaylist(list, httptest.NewRequest("GET", "/index.m3u8", nil), info.ID, user)
				var hls float64
				for _, piece := range regexp.MustCompile(`#EXTINF:([\d.]+)`).FindAllStringSubmatch(list.Body.String(), -1) {
					d, _ := strconv.ParseFloat(piece[1], 64)
					hls += d
				}
				if hls < want.Seconds() {
					t.Errorf("the HLS list holds %.2f s, want %s", hls, want)
				}
			})
		}
	})
}

// The clock of a session is set by its first list alone, and never runs behind.
func TestTheDASHClockStartsAheadOnce(t *testing.T) {
	now := time.Unix(50_000, 0)
	for _, tc := range []struct{ first, want time.Duration }{{2 * time.Second, 2 * time.Second}, {-time.Second, 0}} {
		var line broadcastTimeline
		for _, later := range []time.Duration{tc.first, 5 * time.Second, 0} {
			line.spans = []*deliverySpan{{end: now.Add(later)}}
			if got := line.ahead(now); got != tc.want {
				t.Fatalf("first list %s ahead, then %s: the clock starts %s early, want %s", tc.first, later, got, tc.want)
			}
		}
	}
}

// A library channel is made up to ten seconds ahead of time. Whoever joins it on a web
// page has that in hand besides the usual delay, and may fetch all of it, also when
// their first list was one of the past.
func TestWhoJoinsARunningChannelKeepsWhatWasMadeAhead(t *testing.T) {
	const lead = 10 * time.Second
	for _, first := range []string{"", "?offset=20"} {
		t.Run("first list"+first, func(t *testing.T) {
			h := newStagedChannel(t)
			index := &stagedIndex{name: "main"}
			index.run(h.tag, 0, h.now.Add(lead-time.Minute), 30, 1080)
			ss := h.viewer("x", h.rendition("main", 1080, index), core.ClientCaps{})
			var list string
			for _, query := range []string{first, ""} {
				w := httptest.NewRecorder()
				if err := h.s.serveBroadcastDASH(w, httptest.NewRequest(http.MethodGet, "/x.mpd"+query, nil), ss); err != nil {
					t.Fatal(err)
				}
				list = w.Body.String()
			}
			value := func(name string) string {
				t.Helper()
				m := regexp.MustCompile(name + `="([^"]+)"`).FindStringSubmatch(list)
				if m == nil {
					t.Fatalf("no %s in %s", name, list)
				}
				return m[1]
			}
			opened, err := time.Parse(time.RFC3339Nano, value("availabilityStartTime"))
			if err != nil {
				t.Fatal(err)
			}
			delay, err := time.ParseDuration(strings.ToLower(strings.TrimPrefix(value("suggestedPresentationDelay"), "PT")))
			if err != nil {
				t.Fatal(err)
			}
			pieces := regexp.MustCompile(`<S t="(\d+)" d="(\d+)"`).FindAllStringSubmatch(list, -1)
			start, _ := strconv.ParseInt(pieces[len(pieces)-1][1], 10, 64)
			length, _ := strconv.ParseInt(pieces[len(pieces)-1][2], 10, 64)
			clock, end := h.now.Sub(opened), time.Duration(start+length)
			if end > clock {
				t.Errorf("the newest piece ends %s after the start of the clock, where it is only %s", end, clock)
			}
			if held, want := end-(clock-delay), lead+h.s.latencyPolicy().TargetLatency(); held < want {
				t.Errorf("the player starts with %s in hand, want %s", held, want)
			}
		})
	}
}

// A browser waits for its cushion only while the start has time left. A start whose
// first piece came late opens with what there is.
func TestABrowsersCushionNeverCostsTheStart(t *testing.T) {
	for _, tc := range []struct {
		name     string
		late     time.Duration
		left     time.Duration
		min, max time.Duration
	}{{"time enough", 0, 20 * time.Second, 5 * time.Second, 8 * time.Second}, {"little time left", 3 * time.Second, 6 * time.Second, time.Second, 4 * time.Second}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := smallBroadcastFormat()
				b, err := newBroadcast(t.Context(), &tuneStartupRunner{segment: 2 * time.Second}, elementBroadcastPlanner{broadcastPlan{id: "programme", programme: true, start: time.Now().Add(-time.Minute), end: time.Now().Add(time.Hour), open: coldHoldOpen(f, 90, 0)}, broadcastPlan{id: "after", start: time.Now().Add(time.Hour)}}, f)
				if err != nil {
					t.Fatal(err)
				}
				defer b.close()
				b.segment = 2 * time.Second
				b.origin = b.origin.Add(tc.late)
				if _, err = b.addRendition(t.Context(), "main", core.Decision{}); err != nil {
					t.Fatal(err)
				}
				lease := &broadcastLease{broadcast: b, rendition: "main"}
				ctx, cancel := context.WithTimeout(t.Context(), tc.left)
				defer cancel()
				go func() { time.Sleep(tc.late); b.start() }()
				if err := awaitBroadcastCushion(ctx, lease, true, false, browserOpeningSegments); err != nil {
					t.Fatalf("the start was given up: %v", err)
				}
				if ctx.Err() != nil {
					t.Fatal("the cushion used up the time of the start")
				}
				index, err := lease.renditionOutput(false)
				if err != nil {
					t.Fatal(err)
				}
				var held time.Duration
				for _, seg := range index.Since(-1, 0) {
					held += seg.Duration
				}
				if held < tc.min || held > tc.max {
					t.Fatalf("the first list holds %s, want %s to %s", held, tc.min, tc.max)
				}
			})
		})
	}
}

// Whoever joins a channel that has been running opens at once: what the first viewer
// had to wait for is there. Neither needs more than the other.
func TestABrowserJoinsARunningChannelWithoutAWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := smallBroadcastFormat()
		b, err := newBroadcast(t.Context(), &tuneStartupRunner{segment: 2 * time.Second}, elementBroadcastPlanner{broadcastPlan{id: "programme", programme: true, start: time.Now().Add(-time.Minute), end: time.Now().Add(time.Hour), open: coldHoldOpen(f, 90, 0)}, broadcastPlan{id: "after", start: time.Now().Add(time.Hour)}}, f)
		if err != nil {
			t.Fatal(err)
		}
		defer b.close()
		b.segment = 2 * time.Second
		if _, err = b.addRendition(t.Context(), "main", core.Decision{}); err != nil {
			t.Fatal(err)
		}
		b.start()
		for _, viewer := range []string{"first", "second"} {
			lease := &broadcastLease{broadcast: b, rendition: "main", joined: viewer == "second", reusedRendition: viewer == "second"}
			began := time.Now()
			if err := awaitBroadcastCushion(t.Context(), lease, true, false, browserOpeningSegments); err != nil {
				t.Fatal(err)
			}
			// The clock is a made-up one: this counts waiting, not the machine's speed.
			if waited := time.Since(began); viewer == "second" && waited != 0 {
				t.Fatalf("the second viewer waited %s", waited)
			} else if viewer == "first" && waited < 2*time.Second {
				t.Fatalf("the first viewer waited only %s, so this row shows nothing", waited)
			}
		}
	})
}

// A copied channel opens in a browser with its first three pieces. It isn't converted,
// so the cushion of a converted one is none of its business.
func TestACopiedChannelOpensInABrowserAsBefore(t *testing.T) {
	clock := time.Unix(1_000_000, 0)
	s := &Service{o: Options{Logger: slog.New(slog.DiscardHandler), Now: time.Now}}
	ss := &session{ctx: t.Context(), info: SessionInfo{ID: "copied"}}
	info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1280, Height: 720}}}
	p := s.newRelayProducer(ss, info, core.ClientCaps{Protocol: "plex", Product: "Plex Web"}, core.Decision{Container: transcode.ContainerMPEGTS, VideoCopy: true}, time.Second)
	p.tl.now, p.tl.slates = func() time.Time { return clock }, nil
	for n := range browserOpeningSegments {
		p.tl.ingest(&ownedSegment{dur: time.Second, ext: "ts", data: []byte{byte(n)}})
	}
	if !p.tl.started() {
		t.Fatal("three pieces of a second are there, and the list still waits")
	}
}
