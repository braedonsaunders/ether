package livetv

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// An encoder opens with four pieces of a quarter second and goes on with whole ones. With
// one of the short ones in the first list Apple's player starts late or not at all.
func TestAConvertedChannelOpensOnAppleWithMoreThanAQuarterSecond(t *testing.T) {
	for name, tc := range map[string]struct {
		caps  core.ClientCaps
		least time.Duration // in the first list
	}{
		"Plex on Apple TV":     {plexTV, plexAppleOpening},
		"Plex tvOS":            {core.ClientCaps{Protocol: "plex", Product: "Plex", Platform: "tvOS"}, plexAppleOpening},
		"iPhone":               {core.ClientCaps{Protocol: "plex", Product: "Plex for iOS", Platform: "iOS"}, 0},
		"iPad":                 {core.ClientCaps{Protocol: "plex", Product: "Plex", Platform: "iPadOS"}, 0},
		"Mac":                  {core.ClientCaps{Protocol: "plex", Product: "Plex HTPC", Platform: "macOS"}, 0},
		"Plezy":                {core.ClientCaps{Protocol: "plex", Product: "Plezy", Platform: "tvOS"}, 0},
		"Vela on iPhone":       {core.ClientCaps{Protocol: "vela", Platform: "iOS"}, 2 * time.Second},
		"Jellyfin on Apple TV": {core.ClientCaps{Protocol: "jellyfin", Platform: "tvOS"}, 2 * time.Second},
		"Plex on Android":      {core.ClientCaps{Protocol: "plex", Platform: "Android"}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Unix(1_000_000, 0)
			p := plexAppleProducer(t, "mpegts", tc.caps, &now, core.Decision{Container: transcode.ContainerMPEGTS, VideoCodec: "h264"}, 0)
			var came, opened, listed time.Duration
			for i := 0; i < 12 && listed == 0; i++ {
				dur := 2 * time.Second
				if i < 4 {
					dur = 250 * time.Millisecond
				}
				// Each comes when it is over, as from a provider that sends nothing ahead.
				for came += dur; opened < came && listed == 0; opened += 50 * time.Millisecond {
					now = now.Add(50 * time.Millisecond)
					p.tl.mu.Lock()
					p.tl.tickLocked(now)
					listed = p.tl.elapsed
					p.tl.mu.Unlock()
				}
				if listed == 0 {
					p.tl.ingest(&ownedSegment{dur: dur, ext: "ts", data: []byte("piece")})
					p.tl.mu.Lock()
					listed = p.tl.elapsed
					p.tl.mu.Unlock()
				}
			}
			if tc.least == 0 {
				if listed != 250*time.Millisecond {
					t.Fatalf("another player waits: the first list holds %v", listed)
				}
				return
			}
			if listed < tc.least*3/4 || opened > tc.least+2*time.Second {
				t.Fatalf("the first list holds %v after %v, want about %v", listed, opened, tc.least)
			}
			t.Logf("the first list holds %v after %v", listed, opened)
		})
	}
}
