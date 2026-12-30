package livetv

import (
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func plexAppleProducer(t *testing.T, container string, caps core.ClientCaps, now *time.Time, dec core.Decision, called time.Duration) *relayProducer {
	t.Helper()
	began := now.Add(-called)
	p := testService(t, Options{}).newRelayProducer(&session{info: SessionInfo{ID: "plex-tv", StartedAt: began}},
		core.MediaInfo{Container: container, Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}}, caps, dec, 2*time.Second)
	p.tl.now = func() time.Time { return *now }
	return p
}

var plexTV = core.ClientCaps{Protocol: "plex", Product: "Plex for Apple TV", Platform: "tvOS"}

// Plex on an Apple TV asks for the list every six seconds. A provider that sends
// nothing ahead must not leave it without picture in between.
func TestPlexOnAppleTVHasPictureUntilItLooksAgain(t *testing.T) {
	for _, piece := range []time.Duration{1200 * time.Millisecond, 2 * time.Second, 3 * time.Second, 4 * time.Second, 5 * time.Second, 6 * time.Second} {
		for _, container := range []string{"mpegts", "hls"} {
			t.Run(container+" "+piece.String(), func(t *testing.T) {
				began := time.Unix(1_000_000, 0)
				now := began
				p := plexAppleProducer(t, container, plexTV, &now, core.Decision{VideoCopy: true, Container: transcode.ContainerMPEGTS}, 0)
				const step = 100 * time.Millisecond
				var opened, look time.Time
				var held time.Duration
				for sent := time.Duration(0); now.Sub(began) < 80*time.Second; now = now.Add(step) {
					if at := now.Sub(began); at-sent >= piece {
						sent += piece
						p.tl.ingest(&ownedSegment{dur: piece, ext: "ts", data: []byte("piece")})
					}
					p.tl.mu.Lock()
					p.tl.tickLocked(now)
					listed := p.tl.elapsed
					p.tl.mu.Unlock()
					if listed == 0 {
						continue
					}
					if opened.IsZero() {
						opened, look, held = now, now, listed
						if wait := now.Sub(began) - piece; wait > plexAppleOpening {
							t.Fatalf("the first list came %v after the first piece", wait)
						}
					}
					if now.Sub(opened) > held {
						t.Fatalf("no picture left %v after the start, %v before the next look", now.Sub(opened), plexAppleLook-now.Sub(look))
					}
					if now.Sub(look) >= plexAppleLook {
						look, held = now, listed
					}
				}
				if opened.IsZero() {
					t.Fatal("never opened")
				}
			})
		}
	}
}

func TestTheWaitForPlexOnAppleTVIsOnlyForWhatIsMissing(t *testing.T) {
	copied := core.Decision{VideoCopy: true, Container: transcode.ContainerMPEGTS}
	for name, tc := range map[string]struct {
		caps   core.ClientCaps
		dec    core.Decision
		called time.Duration
		pieces int // of 2 s, all there at once
		listed time.Duration
	}{
		"enough sent ahead":   {caps: plexTV, dec: copied, pieces: 4, listed: 8 * time.Second},
		"Plex tvOS":           {caps: core.ClientCaps{Protocol: "plex", Product: "Plex", Platform: "tvOS"}, dec: copied, pieces: 4, listed: 8 * time.Second},
		"iPhone":              {caps: core.ClientCaps{Protocol: "plex", Product: "Plex for iOS", Platform: "iOS"}, dec: copied, pieces: 1, listed: 2 * time.Second},
		"iPad":                {caps: core.ClientCaps{Protocol: "plex", Product: "Plex", Platform: "iPadOS"}, dec: copied, pieces: 1, listed: 2 * time.Second},
		"Mac":                 {caps: core.ClientCaps{Protocol: "plex", Product: "Plex HTPC", Platform: "macOS"}, dec: copied, pieces: 1, listed: 2 * time.Second},
		"Plezy":               {caps: core.ClientCaps{Protocol: "plex", Product: "Plezy", Platform: "tvOS"}, dec: copied, pieces: 1, listed: 2 * time.Second},
		"called long ago":     {caps: plexTV, dec: copied, called: startPairLimit, pieces: 1, listed: 2 * time.Second},
		"Plex on Android":     {caps: core.ClientCaps{Protocol: "plex", Platform: "Android"}, dec: copied, pieces: 1, listed: 2 * time.Second},
		"Plex Web in Safari":  {caps: core.ClientCaps{Protocol: "plex", Product: "Plex Web", Platform: "Safari"}, dec: copied, pieces: 1, listed: 2 * time.Second},
		"Jellyfin on an iPad": {caps: core.ClientCaps{Protocol: "jellyfin", Platform: "iPadOS"}, dec: copied, pieces: 1, listed: 2 * time.Second},
		"converted":           {caps: plexTV, dec: core.Decision{Container: transcode.ContainerMPEGTS, VideoCodec: "h264"}, pieces: 4, listed: 8 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Unix(1_000_000, 0)
			p := plexAppleProducer(t, "mpegts", tc.caps, &now, tc.dec, tc.called)
			for i := range tc.pieces {
				if p.tl.started() {
					t.Fatalf("began with %d pieces, want %d", i, tc.pieces)
				}
				p.tl.ingest(&ownedSegment{dur: 2 * time.Second, ext: "ts", data: []byte("piece")})
			}
			p.tl.mu.Lock()
			defer p.tl.mu.Unlock()
			if p.tl.elapsed != tc.listed {
				t.Fatalf("the first list holds %v, want %v", p.tl.elapsed, tc.listed)
			}
		})
	}
}

// Plex on Apple waits for three or four pieces. An app that begins where the list
// tells it to must not skip the first of them.
func TestTheStartMarkCoversWhatTheWaitCollected(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	p := plexAppleProducer(t, "mpegts", plexTV, &now, core.Decision{VideoCopy: true, Container: transcode.ContainerMPEGTS}, 0)
	for range 4 {
		p.tl.ingest(&ownedSegment{dur: 2 * time.Second, ext: "ts", data: []byte("piece")})
	}
	list := string(p.tl.render(func(int64, string) string { return "x" }, func(string) string { return "" }))
	if !strings.Contains(list, "#EXT-X-START:TIME-OFFSET=-8.000,") {
		t.Fatal(list)
	}
}
